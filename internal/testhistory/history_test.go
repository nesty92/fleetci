package testhistory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// here runs scripts on this machine.
func here(ctx context.Context, script string, _ io.Reader, out io.Writer) error {
	c := exec.CommandContext(ctx, "sh", "-s")
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(script), out, os.Stderr
	return c.Run()
}

func suite(names ...string) string {
	s := `<testsuite name="s">`
	for _, n := range names {
		s += `<testcase classname="C" name="` + n + `"/>`
	}
	return s + `</testsuite>`
}

// A job's own reports are read, and nothing else in its folder.
func TestCollect(t *testing.T) {
	top := t.TempDir()
	d := filepath.Join(top, "runner-2.1", "_work", "r", "r")
	put := func(p, text string, age time.Duration) {
		t.Helper()
		f := filepath.Join(d, p)
		_ = os.MkdirAll(filepath.Dir(f), 0o755)
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f, time.Now().Add(-age), time.Now().Add(-age))
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", d, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	put("testdata/sample.xml", suite("sample"), 0)
	git("init", "-q")
	git("add", ".")
	put("out/with a space.xml", suite("one", "two"), 0)
	put("go.json", `{"Action":"run","Package":"p","Test":"TestA"}`+"\n"+`{"Action":"pass","Package":"p","Test":"TestA"}`, 0)
	put("same-as-go.xml", `<testsuite><testcase classname="p" name="TestA"/></testsuite>`, 0)
	put("yesterday.xml", suite("old"), 24*time.Hour)
	put("node_modules/x/report.xml", suite("theirs"), 0)
	put("pom.xml", "<project/>", 0)
	put("cut.xml", `<testsuite><testcase classname="C" name="three"/><testcase`, 0)

	b, err := Collect(t.Context(), Place{Shell: here, Dir: top + "/runner-*/_work/r/r", Within: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Outcome{}
	for _, r := range b.Results {
		got[r.Name] = r.Outcome
	}
	if want := (map[string]Outcome{"one": Passed, "two": Passed, "three": Passed, "TestA": Passed}); !reflect.DeepEqual(got, want) {
		t.Errorf("results %v, want %v", got, want)
	}
	if len(b.Code) != 40 || len(b.Notes) != 1 || !strings.Contains(b.Notes[0], "cut.xml") {
		t.Errorf("code %q, notes %q", b.Code, b.Notes)
	}

	none, err := Collect(t.Context(), Place{Shell: here, Dir: top + "/nowhere"})
	if err != nil || len(none.Results) > 0 {
		t.Errorf("no folder: %+v, %v", none, err)
	}
	if _, err := Collect(t.Context(), Place{Shell: here, Dir: "/x; rm -rf y"}); err == nil {
		t.Error("a folder with a command in it is taken")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Collect(ctx, Place{Dir: top, Shell: func(ctx context.Context, _ string, _ io.Reader, _ io.Writer) error { <-ctx.Done(); return ctx.Err() }})
	if err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("a VM that doesn't answer: %v after %v", err, time.Since(start))
	}
}

func TestHistory(t *testing.T) {
	f := File(filepath.Join(t.TempDir(), "state", "tests.db"))
	if v, err := f.Read(t.Context(), Query{}); err != nil || len(v.Tests) > 0 {
		t.Fatalf("no history yet: %+v, %v", v, err)
	}
	id := int64(0)
	keep := func(trusted bool, code string, o Outcome) {
		t.Helper()
		id++
		if err := f.Keep(t.Context(), Job{Forge: "github", Project: "o/r", Name: "test", ID: id, Trusted: trusted, Ended: time.Unix(id, 0)},
			Batch{Code: code, Results: []Result{{Suite: "C", Name: "t", Outcome: o, Seconds: float64(id)}, {Suite: "C", Name: "steady", Outcome: Passed}}}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(q Query) (steady, x Test, v View) {
		t.Helper()
		v, err := f.Read(t.Context(), q)
		if err != nil || len(v.Tests) != 2 {
			t.Fatalf("%+v, %v", v, err)
		}
		return v.Tests[0], v.Tests[1], v
	}
	keep(true, "a", Passed)
	keep(true, "b", Failed)
	if _, x, _ := read(Query{}); x.Flaky != 0 || x.Failing != 1 || x.Failed != 1 || x.Runs != 2 || x.Took != time.Second {
		t.Errorf("failed on other code: %+v", x)
	}
	keep(true, "b", Passed)
	keep(false, "c", Failed)
	keep(false, "c", Passed)
	steady, x, before := read(Query{})
	if x.Flaky != 1 || x.Failing != 0 || x.Runs != 3 {
		t.Errorf("passed and failed on the same code: %+v", x)
	}
	if steady.Flaky != 0 || steady.Failed != 0 {
		t.Errorf("steady: %+v", steady)
	}
	if _, x, _ := read(Query{Forks: true}); x.Flaky != 2 || x.Runs != 5 {
		t.Errorf("with forks: %+v", x)
	}
	keep(true, "d", Failed)
	if _, _, again := read(Query{AsOf: before.AsOf}); !reflect.DeepEqual(again, before) {
		t.Errorf("as of then: %+v\nwas %+v", again, before)
	}
	// The same job told again changes nothing.
	_, _, was := read(Query{})
	id--
	keep(true, "d", Passed)
	if _, _, now := read(Query{}); !reflect.DeepEqual(now, was) {
		t.Errorf("a job kept twice: %+v\nwas %+v", now, was)
	}
	for range keepJobs {
		keep(true, "e", Passed)
	}
	if _, err := f.Read(t.Context(), Query{AsOf: before.AsOf}); !errors.Is(err, ErrForgotten) {
		t.Errorf("a view whose jobs are deleted: %v", err)
	}
	if _, x, _ := read(Query{}); x.Runs != keepJobs {
		t.Errorf("%d runs kept, want %d", x.Runs, keepJobs)
	}
}

// A test is flaky exactly when one version of the code saw it pass and fail,
// whatever the order the runs came in.
func TestFlakyWhateverTheOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	for range 5000 {
		runs := make([]run, 1+r.IntN(8))
		saw := map[string][2]bool{}
		for i := range runs {
			c, bad := fmt.Sprint(r.IntN(4)), r.IntN(2) == 0
			runs[i] = run{outcome: map[bool]Outcome{true: Failed, false: Passed}[bad], code: c}
			s := saw[c]
			s[map[bool]int{true: 1}[bad]] = true
			saw[c] = s
		}
		want := 0
		for _, s := range saw {
			if s[0] && s[1] {
				want++
			}
		}
		if got := (Test{}).judge(runs).Flaky; got != want {
			t.Fatalf("%+v: flaky %d, want %d", runs, got, want)
		}
		r.Shuffle(len(runs), func(i, j int) { runs[i], runs[j] = runs[j], runs[i] })
		if got := (Test{}).judge(runs).Flaky; got != want {
			t.Fatalf("shuffled %+v: flaky %d, want %d", runs, got, want)
		}
	}
}

// Jobs that end at once, as they do, are all kept.
func TestKeepAtOnce(t *testing.T) {
	f := File(filepath.Join(t.TempDir(), "tests.db"))
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			if err := f.Keep(context.Background(), Job{Forge: "gitlab", Project: "g/p", Name: "test", ID: int64(i + 1), Trusted: true},
				Batch{Code: "a", Results: []Result{{Name: "t", Outcome: Passed}}}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if v, err := f.Read(t.Context(), Query{}); err != nil || len(v.Tests) != 1 || v.Tests[0].Runs != 30 {
		t.Errorf("%+v, %v", v, err)
	}
}
