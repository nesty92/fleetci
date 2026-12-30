package mergequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
)

// world is a project in memory: its forge, its git and its CI. Content is a
// sorted list of what was merged, and a commit is "<content>@<parent>".
type world struct {
	t       *testing.T
	rng     *rand.Rand // nil: nothing goes wrong
	now     time.Time
	tip     string
	asked   []Change
	bad     map[string]bool // content parts whose CI fails, "3" or "3+5" together
	clash   map[string]bool // pairs that conflict
	runs    map[string]*fakeRun
	stopped int
	passed  map[string]bool // content a run passed on
	landed  []int
	told    []string
	most    int // runs at once
	kept    []byte
	noCI    bool
	crashed bool
	refused string   // what can't be pushed
	deaf    int      // how many more times taking a request back fails
	order   []string // what was pushed to test
}

type fakeRun struct {
	content string
	ends    time.Time
	status  Status
}

var errBroke = errors.New("broke")

// oops is a failure, at random: before the deed, or after it with the answer
// lost.
func (w *world) oops() bool { return w.rng != nil && w.rng.IntN(25) == 0 }

func content(commit string) string { c, _, _ := strings.Cut(commit, "@"); return c }

func with(c, part string) string {
	parts := strings.Fields(c)
	if !slices.Contains(parts, part) {
		parts = append(parts, part)
	}
	slices.Sort(parts)
	return strings.Join(parts, " ")
}

func (w *world) isBad(c string) bool {
	parts := strings.Fields(c)
	for b := range w.bad {
		all := true
		for _, p := range strings.Split(b, "+") {
			all = all && slices.Contains(parts, p)
		}
		if all {
			return true
		}
	}
	return false
}

func (w *world) Name() string                                  { return "fake/p" }
func (w *world) DefaultBranch(context.Context) (string, error) { return "main", nil }
func (w *world) Remote(context.Context) (string, string, error) {
	return "", "", nil
}
func (w *world) Ref(n int) string { return fmt.Sprint(n) }
func (w *world) Asked(context.Context, string) ([]Change, error) {
	if w.oops() {
		return nil, errBroke
	}
	return slices.Clone(w.asked), nil
}

func (w *world) CI(_ context.Context, _, commit string) (Run, error) {
	if w.oops() {
		return Run{}, errBroke
	}
	r := w.runs[commit]
	if r == nil || w.noCI {
		return Run{}, nil
	}
	if r.status == Running && !w.now.Before(r.ends) {
		r.status = Passed
		if w.isBad(r.content) {
			r.status = Failed
		} else {
			w.passed[r.content] = true
		}
	}
	return Run{1, r.status, "https://ci/" + commit}, nil
}

func (w *world) Stop(_ context.Context, _, commit string) error {
	if w.oops() {
		return errBroke
	}
	if r := w.runs[commit]; r != nil && r.status == Running {
		r.status = Cancelled
		w.stopped++
	}
	return nil
}

func (w *world) Tell(_ context.Context, n int, text string, done bool) error {
	if w.oops() {
		return errBroke
	}
	if done && w.deaf > 0 {
		w.deaf--
		return errBroke
	}
	w.told = append(w.told, fmt.Sprintf("#%d %s", n, text))
	if done {
		w.unask(n)
	}
	if w.oops() {
		return errBroke
	}
	return nil
}

func (w *world) unask(n int) {
	w.asked = slices.DeleteFunc(w.asked, func(c Change) bool { return c.Number == n })
}

func (w *world) fetch(_ context.Context, _ string, cs []Change) (string, map[int]bool, error) {
	have := map[int]bool{}
	for _, c := range cs {
		have[c.Number] = true
	}
	return w.tip, have, nil
}

func (w *world) contains(_ context.Context, tip, commit string) (bool, error) {
	if head, ok := strings.CutPrefix(commit, "head"); ok {
		return slices.Contains(strings.Fields(content(tip)), head), nil
	}
	return tip == commit || strings.HasSuffix(tip, "@"+commit) || strings.Contains(tip, "@"+commit), nil
}

func (w *world) merge(_ context.Context, onto string, i *item) (merged, error) {
	part := strings.TrimPrefix(i.Head, "head")
	for _, p := range strings.Fields(content(onto)) {
		if w.clash[p+"+"+part] || w.clash[part+"+"+p] {
			return merged{}, errConflict
		}
	}
	c := with(content(onto), part)
	return merged{c + "@" + onto, c}, nil
}

func (w *world) files(context.Context, string, string) ([]string, error) { return nil, nil }

func (w *world) push(_ context.Context, _, commit string) error {
	if w.refused != "" && slices.Contains(strings.Fields(content(commit)), w.refused) {
		return errRefused
	}
	if w.oops() {
		return errBroke
	}
	if w.runs[commit] == nil {
		took := 10 * time.Minute
		if w.rng != nil {
			took = time.Duration(1+w.rng.IntN(20)) * time.Minute
		}
		w.runs[commit] = &fakeRun{content(commit), w.now.Add(took), Running}
		w.order = append(w.order, content(commit))
	}
	n := 0
	for _, r := range w.runs {
		if r.status == Running && w.now.Before(r.ends) {
			n++
		}
	}
	w.most = max(w.most, n)
	if w.oops() {
		return errBroke
	}
	return nil
}

func (w *world) remove(context.Context, []string) error {
	if w.oops() {
		return errBroke
	}
	return nil
}

func (w *world) land(_ context.Context, _, commit string) error {
	if w.oops() {
		return errBroke
	}
	if !strings.HasSuffix(commit, "@"+w.tip) {
		return errors.New("rejected: not a fast-forward")
	}
	if !w.passed[content(commit)] {
		w.t.Errorf("main moved to %q, which nothing passed on", content(commit))
	}
	before := strings.Fields(content(w.tip))
	for _, p := range strings.Fields(content(commit)) {
		if !slices.Contains(before, p) {
			var n int
			fmt.Sscan(p, &n)
			w.landed = append(w.landed, n)
			w.unask(n)
		}
	}
	w.tip = commit
	if w.oops() {
		return errBroke
	}
	return nil
}

func (w *world) load(context.Context, string) (*state, error) {
	st := &state{}
	if w.kept == nil {
		return st, nil
	}
	return st, json.Unmarshal(w.kept, st)
}

func (w *world) save(_ context.Context, _ string, st *state) (err error) {
	if w.oops() { // as a crash before it: play and the test restart then
		w.crashed = true
		return errBroke
	}
	w.kept, err = json.Marshal(st)
	return err
}
func (w *world) left(context.Context, string, *item, string, time.Time)       {}
func (w *world) ran(context.Context, string, *item, *path, string, time.Time) {}

func newWorld(t *testing.T, rng *rand.Rand) *world {
	return &world{t: t, rng: rng, now: time.Unix(1_800_000_000, 0), tip: "@", bad: map[string]bool{}, clash: map[string]bool{},
		runs: map[string]*fakeRun{}, passed: map[string]bool{}}
}

func (w *world) queue(runs int) *Queue {
	return &Queue{name: "q", set: Settings{Runs: runs, NoRun: 10 * time.Minute, Timeout: 2 * time.Hour}, forge: w, repo: w, store: w,
		spec: newSpeculator("q", runs), log: hclog.NewNullLogger(), now: func() time.Time { return w.now }}
}

func (w *world) ask(ns ...int) {
	for _, n := range ns {
		w.asked = append(w.asked, Change{Number: n, Head: fmt.Sprintf("head%d", n), Title: "t"})
	}
}

// revive is the queue again, by what it kept, if it crashed.
func (w *world) revive(q *Queue) *Queue {
	if !w.crashed {
		return q
	}
	w.crashed = false
	return w.queue(q.set.Runs)
}

// play runs rounds, a minute apart, until nothing is open.
func (w *world) play(q *Queue, rounds int) {
	w.t.Helper()
	for range rounds {
		if err := q.Round(w.t.Context()); err != nil && w.rng == nil {
			w.t.Fatal(err)
		}
		q = w.revive(q)
		if q.st != nil && len(w.asked) == 0 && !slices.ContainsFunc(q.st.Items, (*item).open) {
			return
		}
		w.now = w.now.Add(time.Minute)
	}
	b, _ := json.MarshalIndent(q.st, "", " ")
	w.t.Fatalf("still open after %d rounds: asked %v\n%s", rounds, w.asked, b)
}

func TestQueue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ask    []int
		runs   int
		set    func(*world)
		landed []int
		told   string // of the last change that didn't
		within time.Duration
	}{
		{name: "one", ask: []int{1}, runs: 4, landed: []int{1}, within: 13 * time.Minute},
		// Each is tested on top of those ahead, at once.
		{name: "three at once", ask: []int{1, 2, 3}, runs: 4, landed: []int{1, 2, 3}, within: 13 * time.Minute},
		{name: "one after another", ask: []int{1, 2, 3}, runs: 1, landed: []int{1, 2, 3}, within: 40 * time.Minute},
		{name: "the first is broken", ask: []int{1, 2, 3}, runs: 8, set: func(w *world) { w.bad["1"] = true }, landed: []int{2, 3}, told: "#1 Not merged: CI failed", within: 13 * time.Minute},
		{name: "two break only together", ask: []int{1, 2, 3}, runs: 4, set: func(w *world) { w.bad["1+2"] = true }, landed: []int{1, 3}, told: "#2 Not merged: CI failed", within: 26 * time.Minute},
		{name: "a conflict with one ahead", ask: []int{1, 2}, runs: 4, set: func(w *world) { w.clash["1+2"] = true }, landed: []int{1}, told: "#2 Not merged: it conflicts", within: 13 * time.Minute},
		{name: "the forge won't take one", ask: []int{1, 2, 3}, runs: 4, set: func(w *world) { w.refused = "2" }, landed: []int{1, 3}, told: "#2 Not merged: the forge refuses", within: 26 * time.Minute},
		{name: "refused", ask: []int{1}, runs: 4, set: func(w *world) { w.asked[0].Refuse = "a reason" }, told: "#1 Not queued: a reason", within: time.Minute},
		{name: "no CI on the queue's branches", ask: []int{1}, runs: 4, set: func(w *world) { w.noCI = true }, told: `no CI ran on the branch "fleetci-queue/main/1-`, within: 12 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t, nil)
			w.ask(tc.ask...)
			if tc.set != nil {
				tc.set(w)
			}
			began := w.now
			w.play(w.queue(tc.runs), 200)
			if !slices.Equal(w.landed, tc.landed) {
				t.Errorf("landed %v, want %v", w.landed, tc.landed)
			}
			if took := w.now.Sub(began); took > tc.within {
				t.Errorf("took %v, want within %v", took, tc.within)
			}
			if tc.told != "" && !strings.Contains(strings.Join(w.told, "\n"), tc.told) {
				t.Errorf("told %q, want %q in it", w.told, tc.told)
			}
			if w.most > tc.runs {
				t.Errorf("%d runs at once, over %d", w.most, tc.runs)
			}
		})
	}
}

// A change that passed both with and without the slow one ahead lands first,
// and the slow one lands on what was tested already.
func TestLandsBeforeItsTurn(t *testing.T) {
	w := newWorld(t, nil)
	q := w.queue(4)
	w.ask(1, 2)
	if err := q.Round(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.runs["1@@"].ends = w.now.Add(time.Hour)
	w.play(q, 200)
	if !slices.Equal(w.landed, []int{2, 1}) {
		t.Errorf("landed %v", w.landed)
	}
	if len(w.order) != 3 {
		t.Errorf("ran %v; the slow one's content had passed with the other", w.order)
	}
}

// One that fails with the slow one ahead waits its turn: landing first, it
// would break that one.
func TestWaitsWhenItBreaksTheOneAhead(t *testing.T) {
	w := newWorld(t, nil)
	w.bad["1+2"] = true
	q := w.queue(4)
	w.ask(1, 2)
	if err := q.Round(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.runs["1@@"].ends = w.now.Add(time.Hour)
	w.play(q, 200)
	if !slices.Equal(w.landed, []int{1}) {
		t.Errorf("landed %v", w.landed)
	}
}

// A change taken out isn't run again while the forge can't be told.
func TestNotQueuedAgainBeforeTold(t *testing.T) {
	w := newWorld(t, nil)
	w.bad["1"], w.deaf = true, 5
	w.ask(1)
	w.play(w.queue(4), 200)
	if len(w.order) != 1 || len(w.told) != 2 {
		t.Errorf("ran %v, told %q", w.order, w.told)
	}
}

// A push to main by someone else has everything tested again, on it.
func TestSomeoneElsePushes(t *testing.T) {
	w := newWorld(t, nil)
	q := w.queue(4)
	w.ask(1, 2)
	for range 5 {
		if err := q.Round(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.now = w.now.Add(time.Minute)
	}
	w.tip = "99@" + w.tip
	w.play(q, 200)
	if !slices.Equal(w.landed, []int{1, 2}) || !slices.Contains(w.order, "1 99") {
		t.Errorf("landed %v after %v", w.landed, w.order)
	}
}

// New commits, or no longer asking, take a change out.
func TestWithdrawn(t *testing.T) {
	w := newWorld(t, nil)
	q := w.queue(4)
	w.ask(1, 2, 3)
	if err := q.Round(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.asked[0].Head = "head7"
	w.unask(2)
	w.now = w.now.Add(time.Minute)
	w.play(q, 200)
	if !slices.Equal(w.landed, []int{3}) || !strings.Contains(strings.Join(w.told, "\n"), "#1 Taken out of the merge queue: New commits") {
		t.Errorf("landed %v, told %q", w.landed, w.told)
	}
}

// Random projects where calls fail before or after their deed, fleetci
// restarts at any time, others push, and changes come, go and get new
// commits. Main only ever gets content that passed (world.land), and in the
// end each change is merged or told why not.
func TestRandomDays(t *testing.T) {
	days := 3000
	if testing.Short() {
		days = 300
	}
	total := 0
	for seed := range days {
		rng := rand.New(rand.NewPCG(uint64(seed), 7))
		w := newWorld(t, rng)
		runs := 1 + rng.IntN(5)
		q := w.queue(runs)
		n := 1 + rng.IntN(8)
		for i := 1; i <= n; i++ {
			if rng.IntN(6) == 0 {
				w.bad[fmt.Sprint(i)] = true
			}
			if rng.IntN(5) == 0 {
				w.bad[fmt.Sprintf("%d+%d", i, 1+rng.IntN(n))] = true
			}
			if rng.IntN(6) == 0 {
				w.clash[fmt.Sprintf("%d+%d", i, 1+rng.IntN(n))] = true
			}
		}
		gone := map[int]bool{}
		next := 1
		for next <= n {
			switch rng.IntN(8) {
			case 0, 1, 2:
				w.ask(next)
				next++
			case 3:
				q = w.queue(runs) // it restarts
			case 4:
				if len(w.asked) > 0 && rng.IntN(4) == 0 {
					c := w.asked[rng.IntN(len(w.asked))].Number
					gone[c] = true
					w.unask(c)
				}
			case 5:
				if rng.IntN(4) == 0 {
					c := fmt.Sprint(100 + next)
					w.tip = with(content(w.tip), c) + "@" + w.tip
				}
			}
			_ = q.Round(t.Context())
			q = w.revive(q)
			w.now = w.now.Add(time.Minute)
		}
		w.play(q, 3000)
		seen := map[int]bool{}
		for _, l := range w.landed {
			if seen[l] {
				t.Errorf("day %d: #%d landed twice", seed, l)
			}
			seen[l] = true
			total++
		}
		for i := 1; i <= n; i++ {
			fine := !gone[i]
			for _, m := range []map[string]bool{w.bad, w.clash} {
				for k := range m {
					fine = fine && !slices.Contains(strings.Split(k, "+"), fmt.Sprint(i))
				}
			}
			if fine && !seen[i] {
				t.Errorf("day %d: #%d had nothing wrong and wasn't merged: %q", seed, i, w.told)
			}
		}
		if t.Failed() {
			t.Fatalf("day %d: landed %v, bad %v, conflicts %v", seed, w.landed, w.bad, w.clash)
		}
	}
	t.Logf("%d changes landed in %d days", total, days)
}
