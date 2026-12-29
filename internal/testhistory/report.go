// Package testhistory keeps what the tests of each job did: it reads the
// reports the job's own tools wrote, in standard formats, and keeps each
// test's result by the code it ran on, so flaky, failing and slow tests
// show. It runs no test.
//
// Collect runs where the job's VM is, Keep where the database is: on a fleet
// those are two machines, and the Batch between them is plain data.
package testhistory

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Outcome is how a test ended.
type Outcome string

const (
	Passed  Outcome = "passed"
	Failed  Outcome = "failed"
	Skipped Outcome = "skipped"
	// Flaky is a test that failed and then passed in one job.
	Flaky Outcome = "flaky"
)

// Result is one test of one job.
type Result struct {
	Suite   string  `json:"suite,omitempty"` // a class, package or file
	Name    string  `json:"name"`
	File    string  `json:"file,omitempty"`
	Outcome Outcome `json:"outcome"`
	Seconds float64 `json:"seconds,omitempty"`
}

// Limits on a report, which a job, maybe a fork's, wrote.
const (
	maxReport = 64 << 20 // bytes of one report
	maxTests  = 100_000  // in a batch
	maxName   = 512      // bytes of a name
	maxDepth  = 32       // of XML elements
)

var errNotReport = errors.New("not a test report")

// parseReport reads a report in any format it knows, told by its content.
func parseReport(r io.Reader) ([]Result, error) {
	b := bufio.NewReaderSize(io.LimitReader(r, maxReport), 4096)
	head, _ := b.Peek(4096)
	head = bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\ufeff")), " \t\r\n")
	switch {
	case bytes.HasPrefix(head, []byte("<")) && bytes.Contains(head, []byte("<testsuite")):
		return parseJUnit(b)
	case bytes.HasPrefix(head, []byte("{")) && bytes.Contains(head, []byte(`"Action":`)):
		return parseGoTest(b)
	}
	return nil, errNotReport
}

// Clean makes a report's text safe to keep and to print.
func Clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	if len(s) > maxName {
		s = s[:maxName]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return strings.TrimSpace(s)
}

// results gathers a report's tests: one seen again was retried, and counts
// once.
type results struct {
	at  map[[2]string]int
	all []Result
}

func (rs *results) add(r Result) error {
	r.Suite, r.Name, r.File = Clean(r.Suite), Clean(r.Name), Clean(r.File)
	if r.Name == "" {
		return nil
	}
	if !(r.Seconds >= 0 && r.Seconds < 1e7) { // NaN too
		r.Seconds = 0
	}
	k := [2]string{r.Suite, r.Name}
	i, ok := rs.at[k]
	if !ok {
		if len(rs.all) == maxTests {
			return errors.New("too many tests")
		}
		if rs.at == nil {
			rs.at = map[[2]string]int{}
		}
		rs.at[k] = len(rs.all)
		rs.all = append(rs.all, r)
		return nil
	}
	p := &rs.all[i]
	p.Outcome = again(p.Outcome, r.Outcome)
	p.Seconds = max(p.Seconds, r.Seconds)
	return nil
}

// again is the outcome of a test seen twice in one job, in either order.
func again(a, b Outcome) Outcome {
	switch {
	case a == b || b == Skipped:
		return a
	case a == Skipped:
		return b
	}
	return Flaky // passed and failed, or flaky already
}

// parseJUnit reads JUnit XML as the many tools that write it do: suites
// nested or not, times with commas, retries as rerunFailure or flakyFailure
// (Surefire) or as the test again. What it has read of a report cut short is
// returned with the error.
func parseJUnit(r io.Reader) ([]Result, error) {
	d := xml.NewDecoder(r)
	d.Strict = false
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	var (
		rs     results
		suites []string
		cur    *Result
		depth  int
		flaky  bool
	)
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return rs.all, nil
		} else if err != nil {
			return rs.all, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxDepth {
				return rs.all, errors.New("nested too deep")
			}
			a := func(name string) string {
				for _, x := range t.Attr {
					if x.Name.Local == name {
						return x.Value
					}
				}
				return ""
			}
			switch t.Name.Local {
			case "testsuite":
				suites = append(suites, a("name"))
			case "testcase":
				suite := a("classname")
				if suite == "" {
					suite = a("class")
				}
				if suite == "" && len(suites) > 0 {
					suite = suites[len(suites)-1]
				}
				s, _ := strconv.ParseFloat(strings.ReplaceAll(a("time"), ",", ""), 64)
				cur, flaky = &Result{Suite: suite, Name: a("name"), File: a("file"), Outcome: Passed, Seconds: s}, false
				if a("status") == "skipped" || a("result") == "skipped" {
					cur.Outcome = Skipped
				}
			case "failure", "error":
				if cur != nil {
					cur.Outcome = Failed
				}
			case "skipped":
				if cur != nil && cur.Outcome == Passed {
					cur.Outcome = Skipped
				}
			case "flakyFailure", "flakyError":
				flaky = true
			}
		case xml.EndElement:
			depth--
			switch t.Name.Local {
			case "testsuite":
				if len(suites) > 0 {
					suites = suites[:len(suites)-1]
				}
			case "testcase":
				if cur != nil {
					if flaky && cur.Outcome == Passed {
						cur.Outcome = Flaky
					}
					if err := rs.add(*cur); err != nil {
						return rs.all, err
					}
					cur = nil
				}
			}
		}
	}
}

// parseGoTest reads "go test -json". A test with no end, as when the
// program panicked or timed out, failed. A package that failed with no test
// failing is a result of its own, with the package's name.
func parseGoTest(r io.Reader) ([]Result, error) {
	type key struct{ pkg, test string }
	var rs results
	open := map[key]bool{}
	var order []key
	failed := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var e struct {
			Action, Package, Test string
			Elapsed               float64
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Action == "" {
			continue // a line of the build's own
		}
		k := key{e.Package, e.Test}
		if e.Test == "" {
			if e.Action == "fail" && !failed[e.Package] {
				lost := slices.ContainsFunc(order, func(k key) bool { return k.pkg == e.Package && open[k] })
				if !lost {
					if err := rs.add(Result{Suite: e.Package, Name: "(package)", Outcome: Failed, Seconds: e.Elapsed}); err != nil {
						return rs.all, err
					}
				}
			}
			continue
		}
		o := map[string]Outcome{"pass": Passed, "fail": Failed, "skip": Skipped}[e.Action]
		if o == "" {
			if e.Action == "run" && !open[k] {
				if len(order) >= maxTests {
					return rs.all, errors.New("too many tests")
				}
				open[k] = true
				order = append(order, k)
			}
			continue
		}
		delete(open, k)
		if o == Failed {
			failed[e.Package] = true
		}
		if err := rs.add(Result{Suite: k.pkg, Name: k.test, Outcome: o, Seconds: e.Elapsed}); err != nil {
			return rs.all, err
		}
	}
	for _, k := range order {
		if open[k] {
			if err := rs.add(Result{Suite: k.pkg, Name: k.test, Outcome: Failed}); err != nil {
				return rs.all, err
			}
		}
	}
	return rs.all, sc.Err()
}

// Batch is what one job's reports said.
type Batch struct {
	// Code is one hash of the files git had checked out, by the VM's word:
	// the same code has the same one on any branch.
	Code    string   `json:"code,omitempty"`
	Results []Result `json:"results"`
	// Choice is what was done to run fewer of them.
	Choice Choice `json:"choice"`
	// Notes are what was left out, and why.
	Notes []string `json:"notes,omitempty"`
}

// Failed is how many of the tests failed.
func (b Batch) Failed() int {
	n := 0
	for _, r := range b.Results {
		if r.Outcome == Failed {
			n++
		}
	}
	return n
}

// Choice is how a job's tests were chosen, by the VM's word.
type Choice struct {
	// Mode is "select" when tests were skipped, "compare" when they only
	// would have been, or "" when nothing was chosen.
	Mode           string   `json:"mode,omitempty"`
	Tests, Skipped int      // in all of the job's test runs
	Wrong          []string `json:"wrong,omitempty"` // would have been skipped, and failed
}
