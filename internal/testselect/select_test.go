package testselect

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// repo is a checkout in memory; a file's text is its hash.
type repo map[string]string

func (r repo) Files() (map[string]string, error) { return r, nil }
func (r repo) Read(p string) (string, error)     { return r[p], nil }

func with(r repo, p, text string) repo {
	n := repo{}
	for k, v := range r {
		n[k] = v
	}
	if text == "" {
		delete(n, p)
	} else {
		n[p] = text
	}
	return n
}

const lib = `import os

LIMIT = 3


def one(x):
    if x > LIMIT:
        return 1
    return 0


def two():
    return 2


def unseen():
    return 3
`

func sample() (*Evidence, repo) {
	r := repo{"lib.py": lib, "test_a.py": "a", "test_b.py": "b", "conftest.py": "c", "data.txt": "d", "README.md": "e"}
	files, _ := r.Files()
	load := Line{Load: true}
	return &Evidence{Commit: "abc", Files: files, Tests: []string{"test_a.py::one", "test_a.py::none", "test_b.py::two"},
		Code: map[string]*Source{"lib.py": {Text: lib, Blocks: blocks(Lines{1: load, 3: load, 6: load, 12: load, 16: load,
			7: {Tests: []int{0}}, 9: {Tests: []int{0}}, 13: {Tests: []int{2}}}, len(lines(lib)))}}}, r
}

func TestSelect(t *testing.T) {
	e, r := sample()
	edit := func(old, new string) repo {
		if strings.Count(lib, old) != 1 {
			t.Fatalf("%q isn't once in the file", old)
		}
		return with(r, "lib.py", strings.Replace(lib, old, new, 1))
	}
	one, none, two := e.Tests[0], e.Tests[1], e.Tests[2]
	for _, tc := range []struct {
		name  string
		now   repo
		rerun []string
		skip  []string
	}{
		{"nothing changed", r, nil, []string{one, none, two}},
		{"a line of one function", edit("return 1", "return 9"), nil, []string{none, two}},
		{"a branch no test took", edit("        return 1\n", "        return 1\n    elif x < 0:\n        return 5\n"), nil, []string{none, two}},
		{"a line added first in a function", edit("def two():\n", "def two():\n    x = 1\n"), nil, []string{one, none}},
		{"a line added last in a function", edit("    return 2\n", "    x = 2\n    return x\n"), nil, []string{one, none}},
		{"a line removed", edit("    return 0\n", ""), nil, []string{none, two}},
		{"a value set on loading", edit("LIMIT = 3", "LIMIT = 4"), nil, nil},
		{"a function's own line", edit("def two():", "def two(x=1):"), nil, nil},
		{"a value added between functions", edit("    return 2\n\n", "    return 2\n\none = two\n"), nil, nil},
		{"code moved out of a function", edit("    return 2\n", "    pass\nreturn_2 = 2\n"), nil, nil},
		{"code no test ran", edit("return 3", "return 4"), nil, nil},
		{"code at the end", with(r, "lib.py", lib+"one = two\n"), nil, nil},
		{"the file is gone", with(r, "lib.py", ""), nil, nil},
		{"a new source file", with(r, "new.py", "x"), nil, nil},
		{"a file coverage doesn't see", with(r, "data.txt", "x"), nil, nil},
		{"a file tests share", with(r, "conftest.py", "x"), nil, nil},
		{"prose", with(r, "README.md", "x"), nil, []string{one, none, two}},
		{"a test file", with(r, "test_a.py", "x"), nil, []string{two}},
		{"a new test file", with(r, "test_c.py", "x"), nil, []string{one, none, two}},
		{"a test that failed lately", r, []string{two}, []string{one, none}},
	} {
		d, err := Select(e, tc.now, tc.rerun)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(d.Skip, tc.skip) {
			t.Errorf("%s: skips %v, want %v (%s)", tc.name, d.Skip, tc.skip, d.All)
		}
		if (d.All != "") != (tc.skip == nil) {
			t.Errorf("%s: why nothing is skipped: %q", tc.name, d.All)
		}
	}
}

// A program of functions that call each other, changed at random: a test
// that would see the change is never skipped.
func TestNoTestThatRanTheChangeIsSkipped(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 3000 {
		n, tests := 1+r.IntN(6), 1+r.IntN(5)
		var text []string
		cov := Lines{}
		body := map[int]int{} // line → its function
		for f := range n {
			text = append(text, fmt.Sprintf("def f%d():", f))
			cov[len(text)] = Line{Load: true}
			for range 1 + r.IntN(4) {
				text = append(text, fmt.Sprintf("    s%d", r.IntN(1000)))
				body[len(text)] = f
			}
		}
		ran := make([][]bool, tests) // test → functions it ran
		e := &Evidence{Files: map[string]string{}, Code: map[string]*Source{}}
		for i := range ran {
			ran[i] = make([]bool, n)
			for f := range ran[i] {
				ran[i][f] = r.IntN(3) == 0
			}
			e.Tests = append(e.Tests, fmt.Sprintf("test_%d.py::t", i))
		}
		for l, f := range body {
			var ts []int
			for i := range ran {
				// A test runs some of a function's lines, always its first.
				if ran[i][f] && (body[l-1] != f || cov[l-1].Load || r.IntN(2) == 0) {
					ts = append(ts, i)
				}
			}
			if ts != nil {
				cov[l] = Line{Tests: ts}
			}
		}
		was := strings.Join(text, "\n")
		e.Files["m.py"] = was
		e.Code["m.py"] = &Source{Text: was, Blocks: blocks(cov, len(text))}

		now, hit := slices.Clone(text), map[int]bool{}
		loads := false
		for range 1 + r.IntN(3) {
			l := 1 + r.IntN(len(text)) // of the old text; edits keep its length
			now[l-1] = fmt.Sprintf("    new%d", r.IntN(1000))
			if f, ok := body[l]; ok {
				hit[f] = true
			} else {
				loads = true
			}
		}
		d, err := Select(e, repo{"m.py": strings.Join(now, "\n")}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if loads && len(d.Skip) > 0 {
			t.Fatalf("a line run on loading changed, and %v are skipped", d.Skip)
		}
		for i, name := range e.Tests {
			for f := range hit {
				if ran[i][f] && slices.Contains(d.Skip, name) {
					t.Fatalf("%s ran f%d, which changed, and is skipped\nwas:\n%s\nnow:\n%s", name, f, was, strings.Join(now, "\n"))
				}
			}
		}
		again, _ := Select(e, repo{"m.py": strings.Join(now, "\n")}, nil)
		if !reflect.DeepEqual(d, again) {
			t.Fatal("the same change got two answers")
		}
	}
}

// Applying diff's hunks to one text gives the other.
func TestDiffRebuildsTheText(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		mk := func() []string {
			s := make([]string, r.IntN(12))
			for i := range s {
				s[i] = string(rune('a' + r.IntN(4)))
			}
			return s
		}
		x, y := mk(), mk()
		var got []string
		at, edits := 0, 0
		for _, h := range diff(x, y) {
			if h.a < at || h.b < h.a || h.a == h.b && h.c == h.d {
				t.Fatalf("diff(%v, %v): hunk %+v after %d", x, y, h, at)
			}
			got = append(append(got, x[at:h.a]...), y[h.c:h.d]...)
			at = h.b
			edits += h.b - h.a + h.d - h.c
		}
		if got = append(got, x[at:]...); !slices.Equal(got, y) {
			t.Fatalf("diff(%v, %v) gives %v", x, y, got)
		}
		// Shortest: as long as the longest common subsequence says.
		l := make([][]int, len(x)+1)
		for i := range l {
			l[i] = make([]int, len(y)+1)
			for j := range l[i] {
				if i > 0 && j > 0 {
					l[i][j] = max(l[i-1][j], l[i][j-1])
					if x[i-1] == y[j-1] {
						l[i][j] = l[i-1][j-1] + 1
					}
				}
			}
		}
		if want := len(x) + len(y) - 2*l[len(x)][len(y)]; edits != want {
			t.Fatalf("diff(%v, %v): %d edits, want %d", x, y, edits, want)
		}
	}
}

func TestEvidenceRoundTrip(t *testing.T) {
	e, _ := sample()
	var b bytes.Buffer
	if err := e.Write(&b); err != nil {
		t.Fatal(err)
	}
	got, err := Read(&b)
	if err != nil || !reflect.DeepEqual(got, e) {
		t.Fatalf("read back %+v, %v", got, err)
	}
	if _, err := Read(strings.NewReader("nonsense")); err == nil {
		t.Error("nonsense is evidence")
	}
}
