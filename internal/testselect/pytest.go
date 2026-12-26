package testselect

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	_ "modernc.org/sqlite" // coverage.py's data file
)

// PytestPlugin is fleetci's adapter for pytest, a plugin of its own.
//
//go:embed adapters/fleetci_pytest.py
var PytestPlugin []byte

// pytestRun is what the plugin writes of one pytest run, or of one of its
// parallel workers.
type pytestRun struct {
	Root     string   `json:"root"`
	Coverage string   `json:"coverage"` // its data's file, beside the run's
	Loaded   []string `json:"loaded"`
	Tests    map[string]struct {
		Files   []string `json:"files"`
		Why     string   `json:"why"`
		Outcome string   `json:"outcome"`
	} `json:"tests"`
}

// FromPytest makes the evidence of a job that ran every test: of all the runs
// the plugin recorded in dir, each with coverage.py's data, which has a
// context per test. A test of several runs needs what it needed in any, and
// passed if it passed in all.
func FromPytest(dir string, c Checkout, commit string) (*Evidence, error) {
	files, err := filepath.Glob(filepath.Join(dir, "run-*.json"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("no run recorded")
	}
	runs := make([]pytestRun, len(files))
	passed := map[string]bool{}
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &runs[i]); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		for t, r := range runs[i].Tests {
			was, again := passed[t]
			passed[t] = r.Outcome == "passed" && (was || !again)
		}
	}
	e := &Evidence{Tool: "pytest", Commit: commit, Code: map[string]*Source{}, Data: map[string][]int{}, Loaded: map[string]bool{}, Always: map[int]string{}}
	if e.Files, err = c.Files(); err != nil {
		return nil, err
	}
	id := make(map[string]int, len(passed)) // in e.Tests; -1 for one that didn't pass
	for t, ok := range passed {
		if ok {
			e.Tests = append(e.Tests, t)
		}
		id[t] = -1
	}
	slices.Sort(e.Tests)
	for i, t := range e.Tests {
		id[t] = i
	}
	cov := map[string]Lines{}
	for _, run := range runs {
		for _, f := range run.Loaded {
			if _, tracked := e.Files[f]; tracked {
				e.Loaded[f] = true
			}
		}
		for t, r := range run.Tests {
			i := id[t]
			if i < 0 {
				continue
			}
			if r.Why != "" {
				e.Always[i] = r.Why
			}
			for _, f := range r.Files {
				if _, tracked := e.Files[f]; tracked {
					e.Data[f] = append(e.Data[f], i)
				}
			}
		}
		file := filepath.Join(dir, filepath.Base(run.Coverage))
		if err := readCoverage(file, run.Root, id, cov); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	for f, tests := range e.Data {
		slices.Sort(tests)
		e.Data[f] = slices.Compact(tests)
	}
	for f, l := range cov {
		if _, tracked := e.Files[f]; !tracked {
			continue
		}
		for n, x := range l {
			slices.Sort(x.Tests)
			x.Tests = slices.Compact(x.Tests)
			l[n] = x
		}
		text, err := c.Read(f)
		if err != nil {
			return nil, err
		}
		e.Code[f] = &Source{Text: text, Blocks: blocks(l, len(lines(text)))}
	}
	return e, nil
}

// reported is the name of a test in pytest's own report: its class and name.
func reported(test string) (suite, name string) {
	head, params := test, ""
	if i := strings.IndexByte(test, '['); i >= 0 {
		head, params = test[:i], test[i:]
	}
	parts := strings.Split(head, "::")
	parts[0] = strings.ReplaceAll(strings.TrimSuffix(parts[0], ".py"), "/", ".")
	last := len(parts) - 1
	return strings.Join(parts[:last], "."), parts[last] + params
}

// Reported gives the tests that reports name so, each "suite\tname". The
// report's suite may lack the folder pytest ran in.
func (e *Evidence) Reported(names []string) []string {
	byName := map[string][]string{}
	for _, n := range names {
		suite, name, _ := strings.Cut(n, "\t")
		byName[name] = append(byName[name], suite)
	}
	var out []string
	for _, t := range e.Tests {
		suite, name := reported(t)
		if slices.ContainsFunc(byName[name], func(s string) bool { return s == suite || strings.HasSuffix(suite, "."+s) }) {
			out = append(out, t)
		}
	}
	return out
}

// readCoverage reads coverage.py's SQLite data: lines (line_bits) or, with
// branch coverage, the arcs between them. A line that ran in no test's
// context ran on loading. What it reads is added to out.
func readCoverage(file, root string, id map[string]int, out map[string]Lines) error {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: file}).EscapedPath()+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	unknown := ""
	add := func(p, context string, line int) {
		rel, in := strings.CutPrefix(p, strings.TrimSuffix(root, "/")+"/")
		if !in || line < 1 {
			return
		}
		rel = path.Clean(rel)
		ls := out[rel]
		if ls == nil {
			ls = Lines{}
			out[rel] = ls
		}
		l := ls[line]
		if context == "" {
			l.Load = true
		} else {
			// The project's own pytest-cov adds "|setup", "|run" or "|teardown".
			// A test's name may have a bar too.
			i, ok := id[context]
			if cut := strings.LastIndexByte(context, '|'); !ok && cut >= 0 {
				i, ok = id[context[:cut]]
			}
			if !ok {
				unknown = context
				return
			}
			// One that didn't pass always runs.
			if i >= 0 && (len(l.Tests) == 0 || l.Tests[len(l.Tests)-1] != i) {
				l.Tests = append(l.Tests, i)
			}
		}
		ls[line] = l
	}
	bits, err := db.Query(`SELECT path, context, numbits FROM line_bits JOIN file ON file.id = file_id JOIN context ON context.id = context_id`)
	if err != nil {
		return err
	}
	defer bits.Close()
	for bits.Next() {
		var p, c string
		var b []byte
		if err := bits.Scan(&p, &c, &b); err != nil {
			return err
		}
		for i, x := range b {
			for k := range 8 {
				if x&(1<<k) != 0 {
					add(p, c, i*8+k)
				}
			}
		}
	}
	if err := bits.Err(); err != nil {
		return err
	}
	arcs, err := db.Query(`SELECT path, context, fromno, tono FROM arc JOIN file ON file.id = file_id JOIN context ON context.id = context_id`)
	if err != nil {
		return err
	}
	defer arcs.Close()
	for arcs.Next() {
		var p, c string
		var from, to int
		if err := arcs.Scan(&p, &c, &from, &to); err != nil {
			return err
		}
		add(p, c, from) // the ends, below 1, are a function's way in and out
		add(p, c, to)
	}
	if err := arcs.Err(); err != nil {
		return err
	}
	if unknown != "" {
		// What it ran would be nobody's, and its test skipped for it.
		return fmt.Errorf("code run by %q, which isn't a test of the record", unknown)
	}
	return nil
}
