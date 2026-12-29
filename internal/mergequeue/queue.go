// Package mergequeue merges changes one after another, and only what passed:
// the target branch only ever moves to content a CI run passed on.
//
// Which combinations to run is decided by Uber's SubmitQueue
// (github.com/uber/submitqueue), used as a library: each change is tested on
// top of guesses at how the changes ahead of it end, the likeliest guesses
// first. When they come true, the change lands at once. The landing rules
// follow SubmitQueue's as well (its orchestrator/controller/speculate), with
// one difference: SubmitQueue applies a change anew as it lands, and this
// queue lands a merge only if its content is what a run passed on.
//
// The runs are the project's own CI, started by pushing a branch. The queue
// needs no VMs, and runs in a process of its own, as its credential may write.
package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/uber/submitqueue/submitqueue/entity"
	"github.com/uber/submitqueue/submitqueue/extension/speculation/speculator"
)

// Prefix starts the name of every branch the queue tests on.
const Prefix = "fleetci-queue/"

// Change is a pull or merge request that asks to be merged.
type Change struct {
	Number int
	Head   string // its commit
	Title  string
	URL    string
	By     string // who asked for the merge
	// Wait is set while it can't be queued yet: its own CI is running.
	Wait bool `json:",omitempty"`
	// Refuse says why it can't be merged, "" when it can.
	Refuse string `json:",omitempty"`
}

// Run is what the project's CI says of a commit.
type Run struct {
	Seen   int // the workflows or pipelines there are; 0 before any
	Status Status
	URL    string
}

// Status is a run's state.
type Status string

const (
	Running   Status = "running"
	Passed    Status = "passed"
	Failed    Status = "failed"
	Cancelled Status = "cancelled"
)

// Forge is a project on GitHub or GitLab.
type Forge interface {
	// Name is the project's, with its forge: "github.com/o/r".
	Name() string
	// DefaultBranch is where changes go unless the settings say otherwise.
	DefaultBranch(ctx context.Context) (string, error)
	// Asked is every open change into the branch that asks to be merged,
	// the one that asked first in front.
	Asked(ctx context.Context, branch string) ([]Change, error)
	// CI is what ran for the commit pushed as the branch.
	CI(ctx context.Context, branch, commit string) (Run, error)
	// Stop cancels it.
	Stop(ctx context.Context, branch, commit string) error
	// Tell comments on the change; done takes its request to merge back.
	Tell(ctx context.Context, number int, text string, done bool) error
	// Remote is the project's git URL, and the HTTP header that signs in.
	Remote(ctx context.Context) (url, header string, err error)
	// Ref is the git ref of a change's head.
	Ref(number int) string
}

// repo is the git side; a test has its own.
type repo interface {
	// fetch updates the branch's tip and the changes' heads. A change whose
	// head can't be had is left out of have.
	fetch(ctx context.Context, branch string, changes []Change) (tip string, have map[int]bool, err error)
	contains(ctx context.Context, tip, commit string) (bool, error)
	// merge merges a change onto a commit: the same input gives the same
	// commit. errConflict when it can't be.
	merge(ctx context.Context, onto string, i *item) (merged, error)
	// files are the paths a change touches.
	files(ctx context.Context, tip, head string) ([]string, error)
	push(ctx context.Context, branch, commit string) error
	remove(ctx context.Context, branches []string) error
	// land moves the branch to the commit, from what the commit is built on
	// only: never by force.
	land(ctx context.Context, branch, commit string) error
}

type merged struct{ Commit, Tree string }

var errConflict = errors.New("conflict")

// item is a change in the queue: one of SubmitQueue's batches, of one change.
type item struct {
	Change
	ID     string
	Queued time.Time
	State  entity.BatchState
	Deps   []string // the items that were ahead of it, open or not since
	Paths  []*path
	// Commit is what is being landed, while State is landing.
	Commit string `json:",omitempty"`
	Bypass bool   `json:",omitempty"` // landed before one ahead of it
	Files  []string
}

func (i *item) open() bool { return !i.State.IsTerminal() }

// path is one guess at how the items ahead end, and its run.
type path struct {
	entity.SpeculationPathEntry
	merged
	Conflict bool   `json:",omitempty"`
	Branch   string `json:",omitempty"`
	URL      string `json:",omitempty"`
	Started  time.Time
	Seen     int
	// Stale is set when the branch moved away from what it tests.
	Stale bool `json:",omitempty"`
}

func (p *path) live() bool { return !p.Status.IsTerminal() }

// state is all a queue keeps, so that a restart goes on where it was.
type state struct {
	Seq   int
	Tip   string
	Items []*item // in queue order; those ended stay while one open looks at them
	// Tested are the trees a run passed on, the newest last.
	Tested []string
	// Say is what the forge still has to be told. A change in it isn't
	// queued again before that.
	Say []say
	// Drop are test branches still to remove.
	Drop  []string
	Error string `json:",omitempty"` // of the last round
	At    time.Time
}

type say struct {
	Number int
	Text   string
	Done   bool
}

// Settings of a queue.
type Settings struct {
	Branch string // "" is the default branch
	Runs   int    // CI runs at once
	// NoRun is how long a pushed branch may go without any CI, and Timeout
	// how long its CI may take.
	NoRun, Timeout time.Duration
}

// Queue merges the changes of one project into one branch.
type Queue struct {
	name  string
	set   Settings
	forge Forge
	repo  repo
	store store
	spec  speculator.Speculator
	log   hclog.Logger
	now   func() time.Time

	st     *state
	merges map[string]merged // merge's answers, by input; "" for a conflict
}

const maxTested = 1000

// Round looks at the project once, and does what can be done.
func (q *Queue) Round(ctx context.Context) error {
	if q.st == nil {
		st, err := q.store.load(ctx, q.name)
		if err != nil {
			return err
		}
		q.st, q.merges = st, map[string]merged{}
	}
	err := q.round(ctx)
	q.st.Error, q.st.At = "", q.now()
	if err != nil {
		q.st.Error = err.Error()
	}
	return errors.Join(err, q.save(ctx))
}

func (q *Queue) save(ctx context.Context) error {
	return q.store.save(context.WithoutCancel(ctx), q.name, q.st)
}

func (q *Queue) round(ctx context.Context) error {
	if q.set.Branch == "" {
		b, err := q.forge.DefaultBranch(ctx)
		if err != nil {
			return err
		}
		q.set.Branch = b
	}
	q.tell(ctx)
	asked, err := q.forge.Asked(ctx, q.set.Branch)
	if err != nil {
		return err
	}
	tip, have, err := q.repo.fetch(ctx, q.set.Branch, asked)
	if err != nil {
		return err
	}
	if tip != q.st.Tip {
		clear(q.merges)
		q.st.Tip = tip
	}
	if err := q.settleLanding(ctx); err != nil {
		return err
	}
	if err := q.take(ctx, asked, have); err != nil {
		return err
	}
	if err := q.watch(ctx); err != nil {
		return err
	}
	if err := q.plan(ctx); err != nil {
		return err
	}
	q.prune()
	q.stopCancelled(ctx)
	q.tell(ctx)
	return nil
}

// settleLanding finishes a landing that a crash or a lost answer cut short.
func (q *Queue) settleLanding(ctx context.Context) error {
	for _, i := range q.st.Items {
		if i.State != entity.BatchStateLanding {
			continue
		}
		in, err := q.repo.contains(ctx, q.st.Tip, i.Commit)
		if err != nil {
			return err
		}
		if in {
			q.end(ctx, i, entity.BatchStateSucceeded, "")
		} else {
			i.State, i.Commit, i.Bypass = entity.BatchStateSpeculating, "", false
		}
	}
	return nil
}

// take adds the changes that newly ask, and drops those that no longer do.
func (q *Queue) take(ctx context.Context, asked []Change, have map[int]bool) error {
	byNumber := map[int]Change{}
	for _, c := range asked {
		byNumber[c.Number] = c
	}
	busy := map[int]bool{}
	for _, i := range q.st.Items {
		if !i.open() {
			continue
		}
		c, still := byNumber[i.Number]
		why := ""
		switch {
		case !still:
			why = "no longer asks to be merged"
		case c.Head != i.Head:
			why = "New commits came after it was queued. Queue it again to merge them."
		case c.Refuse != "":
			why = c.Refuse
		default:
			// Its title stays what it was: it is in the merges tested.
			busy[i.Number] = true
			continue
		}
		q.end(ctx, i, entity.BatchStateCancelled, why)
		if still {
			q.say(i.Number, "Taken out of the merge queue: "+why, true)
		}
	}
	for _, s := range q.st.Say {
		busy[s.Number] = busy[s.Number] || s.Done
	}
	for _, c := range asked {
		if busy[c.Number] {
			continue
		}
		if c.Refuse != "" {
			q.say(c.Number, "Not queued: "+c.Refuse, true)
			continue
		}
		if c.Wait || !have[c.Number] {
			continue
		}
		// Merged already: the forge hasn't closed it yet.
		if in, err := q.repo.contains(ctx, q.st.Tip, c.Head); err != nil {
			return err
		} else if in {
			continue
		}
		files, err := q.repo.files(ctx, q.st.Tip, c.Head)
		if err != nil {
			return err
		}
		q.st.Seq++
		i := &item{Change: c, ID: fmt.Sprintf("%08d", q.st.Seq), Queued: q.now().UTC().Truncate(time.Second), State: entity.BatchStateSpeculating, Files: files}
		var ahead []string
		for _, o := range q.st.Items {
			if o.open() {
				i.Deps = append(i.Deps, o.ID)
				ahead = append(ahead, fmt.Sprintf("#%d", o.Number))
			}
		}
		q.st.Items = append(q.st.Items, i)
		text := "In the merge queue, next in line."
		if len(ahead) > 0 {
			text = "In the merge queue, behind " + strings.Join(ahead, ", ") + "."
		}
		q.say(c.Number, text, false)
		q.log.Info("queued", "change", c.Number, "by", c.By, "behind", ahead)
	}
	return nil
}

// watch reads how the runs go.
func (q *Queue) watch(ctx context.Context) error {
	for _, i := range q.st.Items {
		for _, p := range i.Paths {
			if !p.live() {
				continue
			}
			r, err := q.forge.CI(ctx, p.Branch, p.Commit)
			if err != nil {
				return err
			}
			seen := p.Seen
			p.Seen, p.URL = r.Seen, r.URL
			took := q.now().Sub(p.Started)
			switch {
			case p.Status == entity.SpeculationPathStatusCancelling:
				switch {
				case r.Seen > 0 && r.Status == Running && took < q.set.Timeout:
					continue // still on a machine
				case r.Seen == 0 && took < time.Minute:
					continue // pushed a moment ago: it may start yet
				case r.Seen > 0 && r.Seen == seen && r.Status == Passed:
					q.tested(p.Tree)
				}
				q.ended(ctx, i, p, entity.SpeculationPathStatusCancelled)
			case r.Seen == 0 && took >= q.set.NoRun:
				q.log.Warn("no CI ran on the queue's branch", "change", i.Number, "branch", p.Branch)
				q.ended(ctx, i, p, entity.SpeculationPathStatusFailed)
			case r.Seen == 0:
			case r.Status == Failed:
				q.stop(ctx, p) // its other workflows
				q.ended(ctx, i, p, entity.SpeculationPathStatusFailed)
			case r.Status == Cancelled:
				q.ended(ctx, i, p, entity.SpeculationPathStatusCancelled)
			case r.Status == Passed && r.Seen == seen:
				// Seen twice alike: a workflow that comes a moment after the
				// others counts too.
				q.tested(p.Tree)
				q.ended(ctx, i, p, entity.SpeculationPathStatusPassed)
			case took >= q.set.Timeout:
				q.stop(ctx, p)
				q.ended(ctx, i, p, entity.SpeculationPathStatusFailed)
			}
		}
	}
	return nil
}

func (q *Queue) tested(tree string) {
	if !slices.Contains(q.st.Tested, tree) {
		q.st.Tested = append(q.st.Tested, tree)
	}
	if n := len(q.st.Tested); n > maxTested {
		q.st.Tested = slices.Clone(q.st.Tested[n-maxTested:])
	}
}

// ended notes a run's end, for good.
func (q *Queue) ended(ctx context.Context, i *item, p *path, s entity.SpeculationPathStatus) {
	p.Status = s
	if p.Branch == "" {
		return
	}
	q.st.Drop = append(q.st.Drop, p.Branch)
	with := []string{}
	for _, id := range p.Path.Base() {
		if o := q.item(id); o != nil {
			with = append(with, fmt.Sprintf("%d", o.Number))
		}
	}
	q.log.Info("run ended", "change", i.Number, "on_top_of", with, "status", string(s), "url", p.URL)
	q.store.ran(ctx, q.name, i, p, strings.Join(with, " "), q.now())
}

// stop asks the CI to stop; that it did shows in watch.
func (q *Queue) stop(ctx context.Context, p *path) {
	if err := q.forge.Stop(ctx, p.Branch, p.Commit); err != nil {
		q.log.Warn("a run no longer needed wasn't stopped", "branch", p.Branch, "err", err)
	}
}

// cancel has a path's run stopped, at the round's end. It holds its place
// until it did.
func (q *Queue) cancel(p *path) {
	if p.live() {
		p.Status = entity.SpeculationPathStatusCancelling
	}
}

// stopCancelled stops the runs to cancel, in each round until they did: one
// more workflow may have come since.
func (q *Queue) stopCancelled(ctx context.Context) {
	for _, i := range q.st.Items {
		for _, p := range i.Paths {
			if p.Status == entity.SpeculationPathStatusCancelling {
				q.stop(ctx, p)
			}
		}
	}
}

func (q *Queue) item(id string) *item {
	for _, i := range q.st.Items {
		if i.ID == id {
			return i
		}
	}
	return nil
}

// end closes an item.
func (q *Queue) end(ctx context.Context, i *item, s entity.BatchState, why string) {
	i.State = s
	for _, p := range i.Paths {
		q.cancel(p)
	}
	q.log.Info("left the queue", "change", i.Number, "as", string(s), "why", why, "before_its_turn", i.Bypass, "after", q.now().Sub(i.Queued).Round(time.Second).String())
	q.store.left(ctx, q.name, i, why, q.now())
}

func (q *Queue) say(number int, text string, done bool) {
	q.st.Say = append(q.st.Say, say{number, text, done})
}

// tell says what is left to say, and removes the branches done with. What
// fails is tried again in the next round.
func (q *Queue) tell(ctx context.Context) {
	var left []say
	for _, s := range q.st.Say {
		if err := q.forge.Tell(ctx, s.Number, s.Text, s.Done); err != nil {
			q.log.Warn("the change wasn't told", "change", s.Number, "text", s.Text, "err", err)
			if s.Done { // or it would be queued again
				left = append(left, s)
			}
		}
	}
	q.st.Say = left
	if len(q.st.Drop) > 0 {
		if err := q.repo.remove(ctx, q.st.Drop); err != nil {
			q.log.Warn("test branches weren't removed", "err", err)
			return
		}
		q.st.Drop = nil
	}
}

// prune forgets the items ended that no open one looks at and whose runs
// have stopped.
func (q *Queue) prune() {
	need := map[string]bool{}
	for _, i := range q.st.Items {
		if i.open() {
			for _, d := range i.Deps {
				need[d] = true
			}
		}
	}
	q.st.Items = slices.DeleteFunc(q.st.Items, func(i *item) bool {
		return !i.open() && !need[i.ID] && !slices.ContainsFunc(i.Paths, (*path).live)
	})
}
