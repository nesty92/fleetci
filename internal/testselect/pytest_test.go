package testselect

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type memory map[string]string

func (m memory) Files() (map[string]string, error) {
	out := map[string]string{}
	for p, s := range m {
		out[p] = "h " + s
	}
	return out, nil
}
func (m memory) Read(p string) (string, error) { return m[p], nil }

// Coverage's contexts are matched to the record's tests: by their whole
// names, bars and all, and by pytest-cov's names for a test's parts. One
// that matches none makes no evidence.
func TestFromPytest(t *testing.T) {
	src := memory{"a.py": "def f():\n    return 1\n\ndef g():\n    return 2\n", "data.txt": "x", "conf.txt": "x", "NOTES.md": "x"}
	build := func(contexts map[string]int) (*Evidence, error) {
		dir := t.TempDir()
		rec, _ := json.Marshal(map[string]any{"root": "/w", "coverage": "c", "loaded": []string{"conf.txt"}, "tests": map[string]any{
			"t.py::a[x|y]": map[string]any{"files": []string{"data.txt", "untracked"}, "outcome": "passed"},
			"t.py::b":      map[string]any{"why": "starts another process", "outcome": "passed"},
			"t.py::bad":    map[string]any{"outcome": "failed"},
		}})
		if err := os.WriteFile(filepath.Join(dir, "run-1.json"), rec, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "c"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		do := func(q string, a ...any) {
			t.Helper()
			if _, err := db.Exec(q, a...); err != nil {
				t.Fatal(err)
			}
		}
		do(`CREATE TABLE file (id INTEGER, path TEXT); CREATE TABLE context (id INTEGER, context TEXT);
			CREATE TABLE line_bits (file_id INTEGER, context_id INTEGER, numbits BLOB); CREATE TABLE arc (file_id INTEGER, context_id INTEGER, fromno INTEGER, tono INTEGER);
			INSERT INTO file VALUES (1, '/w/a.py'), (2, '/usr/lib/other.py'); INSERT INTO context VALUES (0, ''); INSERT INTO line_bits VALUES (1, 0, x'12')`) // lines 1 and 4
		n := 0
		for c, line := range contexts {
			n++
			do(`INSERT INTO context VALUES (?, ?)`, n, c)
			do(`INSERT INTO line_bits VALUES (1, ?, ?)`, n, []byte{1 << line})
			do(`INSERT INTO arc VALUES (1, ?, -1, ?)`, n, line)
		}
		return FromPytest(dir, src, "sha")
	}
	e, err := build(map[string]int{"t.py::a[x|y]": 2, "t.py::b|run": 5, "t.py::b|setup": 5, "t.py::bad": 2})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"t.py::a[x|y]", "t.py::b"}; !reflect.DeepEqual(e.Tests, want) {
		t.Errorf("tests %q, want %q", e.Tests, want)
	}
	if want := map[string][]int{"data.txt": {0}}; !reflect.DeepEqual(e.Data, want) {
		t.Errorf("data %v, want %v", e.Data, want)
	}
	if len(e.Always) != 1 || e.Always[1] == "" {
		t.Errorf("always %v", e.Always)
	}
	for _, tc := range []struct{ file, text, skip string }{
		{"a.py", "def f():\n    return 9\n\ndef g():\n    return 2\n", ""}, // a ran it; b always runs
		{"a.py", "def f():\n    return 1\n\ndef g():\n    return 9\n", "t.py::a[x|y]"},
		{"data.txt", "y", ""},
		{"new.txt", "y", ""},  // never seen: every test
		{"conf.txt", "y", ""}, // read outside any test: every test
		{"NOTES.md", "y", "t.py::a[x|y]"},
	} {
		now := memory{}
		for p, s := range src {
			now[p] = s
		}
		now[tc.file] = tc.text
		d, err := Select(e, now, nil)
		if got := strings.Join(d.Skip, " "); err != nil || got != tc.skip {
			t.Errorf("%s changed to %q: skips %q, want %q (%v)", tc.file, tc.text, got, tc.skip, err)
		}
	}
	if _, err := build(map[string]int{"someone": 2}); err == nil || !strings.Contains(err.Error(), "someone") {
		t.Errorf("a context of no test: %v", err)
	}
}

// Prose that a test reads is data, and a test file others import is code.
func TestSelectWhatOthersUse(t *testing.T) {
	base := "def helper():\n    return 1\n\ndef test_x():\n    pass\n"
	src := memory{"README.md": "x", "test_a.py": base, "test_b.py": "from test_a import helper\n"}
	files, _ := src.Files()
	e := &Evidence{Files: files, Tests: []string{"test_a.py::test_x", "test_b.py::test_y", "test_c.py::test_z"},
		Data: map[string][]int{"README.md": {2}},
		Code: map[string]*Source{
			"test_a.py": {Text: base, Blocks: []Block{{2, 3, []int{1}}, {5, 5, []int{0}}}},
			"test_b.py": {Text: src["test_b.py"]},
		}}
	for _, tc := range []struct{ file, text, skip string }{
		{"README.md", "y", "test_a.py::test_x test_b.py::test_y"},
		{"test_a.py", strings.Replace(base, "return 1", "return 2", 1), "test_a.py::test_x test_c.py::test_z"},
		{"test_a.py", "X = 1\n" + base, ""},
	} {
		now := memory{}
		for p, s := range src {
			now[p] = s
		}
		now[tc.file] = tc.text
		d, err := Select(e, now, nil)
		if got := strings.Join(d.Skip, " "); err != nil || got != tc.skip {
			t.Errorf("%s changed: skips %q, want %q (%v)", tc.file, got, tc.skip, err)
		}
	}
}

// Each way to write an import of a test file is seen; a mere mention isn't one.
func TestImported(t *testing.T) {
	for text, want := range map[string]bool{
		"from tests.test_a import x\n":                                     true,
		"from tests import (\n    test_b,  # (it)\n    test_a,\n)\n":       true,
		"from tests import \\\n    test_b, \\\n    test_a\n":               true,
		"m = importlib.import_module(\n    \"tests.test_a\")\n":            true,
		"from tests import (test_b)\n\ndef test_a():\n    pass\n":          false,
		"from tests import (\n    test_b,\n)\n\ndef test_a():\n    pass\n": false,
	} {
		e := &Evidence{Code: map[string]*Source{"tests/test_a.py": {Text: "import test_a"}, "other.py": {Text: text}}}
		if got := e.imported("tests/test_a.py"); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

func TestReported(t *testing.T) {
	e := &Evidence{Tests: []string{"a/tests/test_x.py::TestC::test_y[p::q-1]", "a/tests/test_x.py::test_z", "test_z.py::test_z"}}
	got := e.Reported([]string{"tests.test_x.TestC\ttest_y[p::q-1]", "a.tests.test_x\ttest_z", "other\ttest_z", ""})
	if want := e.Tests[:2]; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
