package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/uber/submitqueue/submitqueue/entity"
	"github.com/uber/submitqueue/submitqueue/extension/speculation/allocator/sticky"
	"github.com/uber/submitqueue/submitqueue/extension/speculation/generator/bestfirst"
	"github.com/uber/submitqueue/submitqueue/extension/speculation/speculator"
	"github.com/uber/submitqueue/submitqueue/extension/speculation/speculator/standard"
)

// The prices are SubmitQueue's own defaults: a change that passed on top of
// everything ahead of it is ten times likelier to land, in odds, and one that
// failed so 0.3 times. Before that all changes are alike.
const (
	basePrice  = 0.9
	oddsPassed = 10
	oddsFailed = 0.3
)

type price struct{}

func (price) Score(_ context.Context, _ entity.Batch, set entity.SpeculationPathSet) (float64, error) {
	odds := basePrice / (1 - basePrice)
	for _, e := range set.Paths {
		if len(e.Path.Base()) < len(e.Path.Dependencies) {
			continue // it guessed that one ahead fails
		}
		switch e.Status {
		case entity.SpeculationPathStatusPassed:
			odds *= oddsPassed
		case entity.SpeculationPathStatusFailed:
			odds *= oddsFailed
		}
	}
	return odds / (1 + odds), nil
}

func newSpeculator(name string, runs int) speculator.Speculator {
	return standard.New(speculator.Config{QueueName: name}, bestfirst.New(price{}), sticky.New(runs))
}

// plan lands and fails what is decided, and starts the runs worth starting.
func (q *Queue) plan(ctx context.Context) error {
	for {
		if err := q.refresh(ctx); err != nil {
			return err
		}
		moved, err := q.decide(ctx)
		if err != nil {
			return err
		}
		if moved {
			continue // what it means for those behind
		}
		moved, err = q.start(ctx)
		if err != nil || !moved {
			return err
		}
	}
}

// broken says whether a guess of the path's turned out wrong.
func (q *Queue) broken(p *path) bool {
	return slices.ContainsFunc(p.Path.Dependencies, func(d entity.PathDependency) bool {
		o := q.item(d.Batch)
		return !o.open() && (o.State == entity.BatchStateSucceeded) != (d.Assumption == entity.DependencyAssumptionSucceeds)
	})
}

// settled says whether every guess of the path's came true.
func (q *Queue) settled(p *path) bool {
	return !q.broken(p) && !slices.ContainsFunc(p.Path.Dependencies, func(d entity.PathDependency) bool { return q.item(d.Batch).open() })
}

// build is what the path's guesses give on the branch as it is now: the items
// it takes to land and hasn't seen land yet, then its own.
func (q *Queue) build(ctx context.Context, i *item, p entity.SpeculationPath) (merged, error) {
	at := merged{Commit: q.st.Tip}
	for _, d := range p.Base() {
		if o := q.item(d); o.open() {
			var err error
			if at, err = q.merge(ctx, at.Commit, o); err != nil {
				return merged{}, err
			}
		}
	}
	return q.merge(ctx, at.Commit, i)
}

func (q *Queue) merge(ctx context.Context, onto string, i *item) (merged, error) {
	key := onto + " " + i.ID
	m, ok := q.merges[key]
	if !ok {
		var err error
		if m, err = q.repo.merge(ctx, onto, i); err != nil && !errors.Is(err, errConflict) {
			return m, err
		}
		q.merges[key] = m
	}
	if m.Commit == "" {
		return m, errConflict
	}
	return m, nil
}

// refresh stops the runs that can't matter any more: a guess of theirs was
// wrong, or the branch moved so that landing would give other content than
// they test. The latter are forgotten once stopped, to be run anew.
func (q *Queue) refresh(ctx context.Context) error {
	for _, i := range q.st.Items {
		if i.State != entity.BatchStateSpeculating {
			continue
		}
		for _, p := range i.Paths {
			if p.Stale {
				continue
			}
			if q.broken(p) {
				q.cancel(p)
				continue
			}
			m, err := q.build(ctx, i, p.Path)
			if err != nil && !errors.Is(err, errConflict) {
				return err
			}
			if p.Conflict != (err != nil) || !p.Conflict && m.Tree != p.Tree {
				p.Stale = true
				q.cancel(p)
			}
		}
		i.Paths = slices.DeleteFunc(i.Paths, func(p *path) bool { return p.Stale && !p.live() })
	}
	return nil
}

// decide lands every item that may land and fails those that can't any more,
// and says whether there was any: it may decide others.
func (q *Queue) decide(ctx context.Context) (bool, error) {
	moved := false
	for _, i := range q.st.Items {
		if i.State != entity.BatchStateSpeculating {
			continue
		}
		p, bypass := q.landable(i)
		if p != nil {
			// Landing changes what every other run stands for.
			return true, q.land(ctx, i, p, bypass)
		}
		if why := q.hopeless(i); why != "" {
			q.end(ctx, i, entity.BatchStateFailed, why)
			q.say(i.Number, "Not merged: "+why, true)
			moved = true
		}
	}
	return moved, nil
}

// landable is the path an item can land by: it passed, and every guess came
// true. Or, before that is known, one that passed without the items still
// open, when others passed for every other way those may end: the item then
// lands before them.
func (q *Queue) landable(i *item) (p *path, bypass bool) {
	var open []string
	for _, d := range i.Deps {
		if q.item(d).open() {
			open = append(open, d)
		}
	}
	passed := map[string]*path{} // by its guesses on the open ones
	for _, p := range i.Paths {
		if p.Status != entity.SpeculationPathStatusPassed || p.Stale || q.broken(p) {
			continue
		}
		if q.settled(p) {
			return p, false
		}
		guess := ""
		for _, d := range p.Path.Dependencies {
			if slices.Contains(open, d.Batch) {
				guess += string(d.Assumption[0]) // succeeds, fails
			}
		}
		passed[guess] = p
	}
	if len(open) < 20 && len(passed) == 1<<len(open) {
		alone := make([]byte, len(open))
		for n := range alone {
			alone[n] = 'f'
		}
		return passed[string(alone)], true
	}
	return nil, false
}

// hopeless says why no run can get an item merged any more, "" while one may:
// everything ahead has ended, and what is left of its runs failed.
func (q *Queue) hopeless(i *item) string {
	if slices.ContainsFunc(i.Deps, func(d string) bool { return q.item(d).open() }) {
		return ""
	}
	why := ""
	for _, p := range i.Paths {
		if q.broken(p) {
			continue
		}
		switch {
		case p.Stale || p.live() || p.Status == entity.SpeculationPathStatusPassed:
			return ""
		case p.Conflict:
			return "it conflicts with the branch. Resolve that, then queue it again."
		case p.Status == entity.SpeculationPathStatusCancelled:
			why = "its CI run was cancelled: " + p.URL
		case p.Seen == 0:
			why = fmt.Sprintf("no CI ran on the branch %q. Have the project's CI run on branches named %s**.", p.Branch, Prefix)
		default:
			why = "CI failed on it together with what was merged before it: " + p.URL
		}
	}
	return why
}

// land moves the branch to what the path tested.
func (q *Queue) land(ctx context.Context, i *item, p *path, bypass bool) error {
	m, err := q.merge(ctx, q.st.Tip, i)
	if err != nil {
		return err
	}
	if m.Tree != p.Tree || !slices.Contains(q.st.Tested, m.Tree) {
		// refresh saw to this; the one thing the queue is for is checked again.
		return fmt.Errorf("#%d isn't landed: its merge isn't what was tested", i.Number)
	}
	i.State, i.Commit, i.Bypass = entity.BatchStateLanding, m.Commit, bypass
	if err := q.save(ctx); err != nil {
		return err
	}
	if err := q.repo.land(ctx, q.set.Branch, m.Commit); err != nil {
		// Whether it did is seen in the next round (settleLanding).
		return fmt.Errorf("landing #%d: %w", i.Number, err)
	}
	q.st.Tip = m.Commit
	clear(q.merges)
	q.end(ctx, i, entity.BatchStateSucceeded, "")
	return q.save(ctx)
}

// start asks SubmitQueue what to run next, and starts it. It says whether
// something was decided without a run, so that there may be more to do.
func (q *Queue) start(ctx context.Context) (bool, error) {
	var batches []entity.Batch
	var sets []entity.SpeculationPathSet
	open := false
	for _, i := range q.st.Items {
		open = open || i.open()
		b := entity.Batch{ID: i.ID, Queue: q.name, Contains: []string{i.ID}, State: i.State, Version: 1}
		if i.open() {
			b.Dependencies = i.Deps
		}
		batches = append(batches, b)
		set := entity.SpeculationPathSet{Queue: q.name, Head: i.ID, Version: 1}
		for _, p := range i.Paths {
			set.Paths = append(set.Paths, p.SpeculationPathEntry)
		}
		if len(set.Paths) > 0 {
			sets = append(sets, set)
		}
	}
	if !open {
		return false, nil
	}
	todo, err := q.spec.Speculate(ctx, batches, sets)
	if err != nil {
		return false, err
	}
	moved := false
	for _, a := range todo {
		i := q.item(a.Path.Head)
		if a.Action != entity.PathActionBuild || i == nil || i.State != entity.BatchStateSpeculating {
			continue
		}
		p := &path{Started: q.now(), SpeculationPathEntry: entity.SpeculationPathEntry{ID: a.Path.ID(), Path: a.Path, Attempt: 1, Version: 1}}
		p.merged, err = q.build(ctx, i, a.Path)
		switch {
		case errors.Is(err, errConflict):
			p.Status, p.Conflict, moved = entity.SpeculationPathStatusFailed, true, true
		case err != nil:
			return false, err
		case slices.Contains(q.st.Tested, p.Tree):
			p.Status, moved = entity.SpeculationPathStatusPassed, true
		default:
			p.Status = entity.SpeculationPathStatusBuilding
			p.Branch = fmt.Sprintf("%s%s/%d-%.12s", Prefix, q.set.Branch, i.Number, p.Commit)
			// Dropped by a crash after the push, it would be pushed again: the
			// same commit to the same branch, which starts no second run.
			q.st.Drop = slices.DeleteFunc(q.st.Drop, func(b string) bool { return b == p.Branch })
			if err := q.repo.push(ctx, p.Branch, p.Commit); errors.Is(err, errRefused) {
				// This one alone: the others needn't wait for it.
				why := "the forge refuses its commits from the merge queue: " + err.Error()
				q.end(ctx, i, entity.BatchStateFailed, why)
				q.say(i.Number, "Not merged: "+why, true)
				return true, nil
			} else if err != nil {
				return false, fmt.Errorf("pushing %s: %w", p.Branch, err)
			}
			q.log.Info("run started", "change", i.Number, "branch", p.Branch)
		}
		i.Paths = append(i.Paths, p)
	}
	return moved, nil
}
