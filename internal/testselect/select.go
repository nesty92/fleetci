package testselect

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// Checkout is the code a job is about to test.
type Checkout interface {
	// Files is the hash of each file, by path, as Evidence.Files is.
	Files() (map[string]string, error)
	Read(path string) (string, error)
}

// Decision is what may be skipped, and why the rest isn't.
type Decision struct {
	Commit string `json:"commit"` // the evidence's
	// Skip are the tests the change can't affect.
	Skip []string `json:"skip"`
	// All says why nothing is skipped, "" when something may be.
	All string `json:"all,omitempty"`
	// Changed is each changed file, and what it needs run.
	Changed []Change `json:"changed"`
}

type Change struct {
	Path  string `json:"path"`
	Needs string `json:"needs"`
	Tests int    `json:"tests"`
}

// Select says which of the evidence's tests the checkout can't have
// affected. The same evidence, checkout and rerun give the same answer.
//
//   - A changed line needs every test that ran its block. A changed line
//     that loading the file runs, or in a block no test was seen in, needs
//     them all.
//   - A changed test file needs its own tests, unless another file may
//     import it: then it is code like any other.
//   - A changed data file needs the tests that opened it, or them all when
//     it was read outside any test.
//   - Any other changed, new or missing file needs them all, unless it is
//     inert: prose.
//   - The tests in rerun, those that failed lately or are flaky, are never
//     skipped. Nor are those that do what can't be followed, or a test the
//     evidence doesn't have.
func Select(e *Evidence, c Checkout, rerun []string) (Decision, error) {
	d := Decision{Commit: e.Commit}
	now, err := c.Files()
	if err != nil {
		return d, err
	}
	need := make([]bool, len(e.Tests))
	all := func(p, why string) {
		d.Changed = append(d.Changed, Change{p, why, len(e.Tests)})
		if d.All == "" {
			d.All = p + ": " + why
		}
	}
	some := func(p, why string, tests []int) {
		for _, t := range tests {
			need[t] = true
		}
		d.Changed = append(d.Changed, Change{p, why, len(tests)})
	}
	byFile := map[string][]int{}
	for i, t := range e.Tests {
		f, _, _ := strings.Cut(t, "::")
		byFile[f] = append(byFile[f], i)
	}
	for _, p := range changed(e.Files, now) {
		_, had := e.Files[p]
		_, has := now[p]
		src, measured := e.Code[p]
		switch {
		case e.Loaded[p] && !measured:
			all(p, "a file read outside any test")
		case inert(p) && len(e.Data[p]) == 0:
			some(p, "prose", nil)
		case isTest(p) && !had:
			some(p, "a new test file: its tests always run", nil)
		case isTest(p) && len(byFile[p]) > 0 && !e.imported(p):
			some(p, "a test file: its own tests", byFile[p])
		case !had:
			all(p, "a new file, which no evidence covers")
		case !has:
			all(p, "removed")
		case !measured && len(e.Data[p]) > 0 && !shared(p):
			some(p, "the tests that opened it", e.Data[p])
		case !measured:
			all(p, "a file whose tests aren't known")
		default:
			text, err := c.Read(p)
			if err != nil {
				return d, err
			}
			if tests, why := src.affected(text); why != "" {
				all(p, why)
			} else {
				some(p, "the tests that ran the changed code", tests)
			}
		}
	}
	if d.All != "" {
		return d, nil
	}
	again := map[string]bool{}
	for _, t := range rerun {
		again[t] = true
	}
	for i, t := range e.Tests {
		if !need[i] && !again[t] && e.Always[i] == "" {
			d.Skip = append(d.Skip, t)
		}
	}
	return d, nil
}

// affected is the tests that ran what changed between the file's text and
// now, or why that can't be said.
func (s *Source) affected(now string) ([]int, string) {
	was, is := lines(s.Text), lines(now)
	var out []int
	for _, h := range diff(was, is) {
		// The hunk replaces was[h.a:h.b] with is[h.c:h.d]. With nothing
		// removed, it goes into the block of the line before or after it.
		var b *Block
		if h.a == h.b {
			if b = s.block(h.a); b == nil {
				b = s.block(h.a + 1)
			}
			if b == nil {
				return nil, fmt.Sprintf("code added after line %d, which runs whenever the file is loaded", h.a)
			}
		} else {
			for l := h.a + 1; l <= h.b; l++ {
				if b = s.block(l); b == nil {
					return nil, fmt.Sprintf("line %d runs whenever the file is loaded", l)
				}
			}
			// No line loading runs is among them, so one block has them all.
		}
		if len(b.Tests) == 0 {
			return nil, fmt.Sprintf("line %d is in code no test was seen running", b.First)
		}
		// What the hunk leaves there has to be inside the block still: deeper
		// than the line that opens it. A line at its depth or less would run
		// on loading, or belong to other code.
		if b.First == 1 {
			return nil, "code before the file's first line that ran"
		}
		open := indent(was[b.First-2])
		for _, l := range is[h.c:h.d] {
			if strings.TrimSpace(l) != "" && indent(l) <= open {
				return nil, fmt.Sprintf("code added near line %d may run whenever the file is loaded", h.a+1)
			}
		}
		out = append(out, b.Tests...)
	}
	slices.Sort(out)
	return slices.Compact(out), ""
}

// indent is how deep a line starts, a tab counting as eight.
func indent(l string) int {
	n := 0
	for _, r := range l {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 8 - n%8
		default:
			return n
		}
	}
	return n
}

func (s *Source) block(line int) *Block {
	i, ok := slices.BinarySearchFunc(s.Blocks, line, func(b Block, l int) int {
		switch {
		case b.Last < l:
			return -1
		case b.First > l:
			return 1
		}
		return 0
	})
	if !ok {
		return nil
	}
	return &s.Blocks[i]
}

// changed is the paths whose files differ, sorted.
func changed(was, now map[string]string) []string {
	var out []string
	for p, h := range was {
		if now[p] != h {
			out = append(out, p)
		}
	}
	for p := range now {
		if _, ok := was[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// imported says whether other files may import the test file p: an import in
// one of them has its name, on its own line or in the parentheses after.
func (e *Evidence) imported(p string) bool {
	name := strings.TrimSuffix(path.Base(p), path.Ext(p))
	for f, src := range e.Code {
		if f == p || !strings.Contains(src.Text, name) {
			continue
		}
		more := false // the import goes on
		for l := range strings.SplitSeq(src.Text, "\n") {
			at := strings.Index(l, "import")
			if (more || at >= 0) && strings.Contains(l, name) {
				return true
			}
			code, _, _ := strings.Cut(l, "#")
			code = strings.TrimSpace(code)
			switch {
			case strings.HasSuffix(code, "\\"):
				more = more || at >= 0
			case at >= 0:
				more = strings.LastIndexByte(code, '(') > strings.LastIndexByte(code, ')')
			case strings.Contains(code, ")"):
				more = false
			}
		}
	}
	return false
}

// inert says whether a file is prose, which no test is taken to read.
func inert(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".md", ".rst":
		return true
	}
	return false
}

// shared says whether a file is read before any test, by Python, pytest or
// the install, so that the tests seen opening it aren't all that need it.
func shared(p string) bool {
	switch path.Ext(p) {
	case ".py", ".toml", ".cfg", ".ini", ".lock", ".pth":
		return true
	}
	return strings.HasPrefix(path.Base(p), "requirements")
}

// isTest says whether p is a test file by pytest's own default names.
// conftest.py isn't: it serves other files' tests.
func isTest(p string) bool {
	b := path.Base(p)
	return strings.HasSuffix(b, ".py") && (strings.HasPrefix(b, "test_") || strings.HasSuffix(b, "_test.py"))
}

// Summary is a Decision as the history keeps it.
type Summary struct {
	Tests int    `json:"tests"` // the tool found
	Skip  int    `json:"skip"`
	All   string `json:"all,omitempty"`
}
