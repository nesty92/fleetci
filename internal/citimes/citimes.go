// Package citimes says where a project's CI time goes, from what its forge
// already knows of past runs: when each job was queued, started and ended, and
// each of its steps. Nothing is recorded, and any runner may have run them.
package citimes

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

// Kind is what a part of a job does.
type Kind int

const (
	// Work is what the job is for, and anything not known to be else.
	Work Kind = iota
	// Setup comes before it: the runner's own start, checkout, tools, caches.
	Setup
	// After is saving caches, uploading, cleaning up.
	After
)

// Part is a step of a job, or a section of its log.
type Part struct {
	Name string
	Kind Kind
	Took time.Duration
}

// Job is one that succeeded.
type Job struct {
	Name                   string
	Queued, Started, Ended time.Time
	Parts                  []Part // none when the forge doesn't have them any more
}

// Run is a workflow's run, or a pipeline.
type Run struct {
	Workflow string
	Jobs     []Job
	// Whole says every job of it succeeded: only then is its time counted.
	Whole bool
}

// Spread is what half the runs took at most, and nine in ten.
type Spread struct{ Half, Most time.Duration }

func spread(d []time.Duration) Spread {
	if len(d) == 0 {
		return Spread{}
	}
	d = slices.Sorted(slices.Values(d))
	return Spread{d[(len(d)-1)/2], d[(len(d)*9+9)/10-1]}
}

// Workflow is a workflow's runs together.
type Workflow struct {
	Name string
	Runs int
	Took Spread // from its first job queued to its last ended
	Last string // the job that ends last most often
}

// JobTimes is a job's runs together.
type JobTimes struct {
	Workflow, Name string
	Runs           int
	Wait, Took     Spread
	Setup          float64       // the share of its time before and after its work
	Total          time.Duration // on a machine, over all runs
	parts          bool
}

// Known says whether the job's parts are, and with them Setup.
func (j JobTimes) Known() bool { return j.parts }

// PartTimes is a part of a job, over its runs.
type PartTimes struct {
	Workflow, Job, Name string
	Took                Spread
	Share               float64 // of all the machine time
}

// Report is where the time went.
type Report struct {
	From, To  time.Time
	Total     time.Duration // on machines
	Workflows []Workflow
	Jobs      []JobTimes  // the most time first
	Parts     []PartTimes // the same
	Look      []string    // what to look at
}

// Of reports on the runs.
func Of(runs []Run) Report {
	var r Report
	type key struct{ workflow, job, part string }
	took, last := map[string][]time.Duration{}, map[string]map[string]int{}
	jobs, parts := map[key][]Job{}, map[key][]time.Duration{}
	known, total := map[key]time.Duration{}, map[key]time.Duration{}
	for _, run := range runs {
		var first, end time.Time
		ender := ""
		for _, j := range run.Jobs {
			if first.IsZero() || j.Queued.Before(first) {
				first = j.Queued
			}
			if j.Ended.After(end) {
				end, ender = j.Ended, j.Name
			}
			k := key{workflow: run.Workflow, job: j.Name}
			jobs[k] = append(jobs[k], j)
			r.Total += j.Ended.Sub(j.Started)
			total[k] += j.Ended.Sub(j.Started)
			sum := map[string]time.Duration{} // two steps may share a name
			for _, p := range j.Parts {
				sum[p.Name] += p.Took
				known[k] += p.Took
			}
			for name, d := range sum {
				parts[key{run.Workflow, j.Name, name}] = append(parts[key{run.Workflow, j.Name, name}], d)
			}
		}
		if len(run.Jobs) == 0 {
			continue
		}
		if r.From.IsZero() || first.Before(r.From) {
			r.From = first
		}
		if end.After(r.To) {
			r.To = end
		}
		if run.Whole {
			took[run.Workflow] = append(took[run.Workflow], end.Sub(first))
			if last[run.Workflow] == nil {
				last[run.Workflow] = map[string]int{}
			}
			last[run.Workflow][ender]++
		}
	}
	for name, d := range took {
		w := Workflow{Name: name, Runs: len(d), Took: spread(d)}
		for job, n := range last[name] {
			if m := last[name][w.Last]; n > m || n == m && job < w.Last {
				w.Last = job
			}
		}
		r.Workflows = append(r.Workflows, w)
	}
	for k, js := range jobs {
		t := JobTimes{Workflow: k.workflow, Name: k.job, Runs: len(js)}
		var wait, ran []time.Duration
		var other, all time.Duration
		for _, j := range js {
			wait = append(wait, max(j.Started.Sub(j.Queued), 0))
			ran = append(ran, j.Ended.Sub(j.Started))
			t.Total += j.Ended.Sub(j.Started)
			for _, p := range j.Parts {
				all += p.Took
				if p.Kind != Work {
					other += p.Took
				}
			}
		}
		t.Wait, t.Took = spread(wait), spread(ran)
		if all > 0 {
			t.parts, t.Setup = true, float64(other)/float64(all)
		}
		r.Jobs = append(r.Jobs, t)
	}
	for k, d := range parts {
		var sum time.Duration
		for _, x := range d {
			sum += x
		}
		p := PartTimes{Workflow: k.workflow, Job: k.job, Name: k.part, Took: spread(d)}
		// Of the job's time in the runs whose parts are known, then of all.
		if of := (key{workflow: k.workflow, job: k.job}); known[of] > 0 && r.Total > 0 {
			p.Share = float64(sum) / float64(known[of]) * float64(total[of]) / float64(r.Total)
		}
		r.Parts = append(r.Parts, p)
	}
	slices.SortFunc(r.Workflows, func(a, b Workflow) int {
		return cmp.Or(cmp.Compare(b.Took.Half, a.Took.Half), cmp.Compare(a.Name, b.Name))
	})
	slices.SortFunc(r.Jobs, func(a, b JobTimes) int {
		return cmp.Or(cmp.Compare(b.Total, a.Total), cmp.Compare(a.Workflow+a.Name, b.Workflow+b.Name))
	})
	slices.SortFunc(r.Parts, func(a, b PartTimes) int {
		return cmp.Or(cmp.Compare(b.Share, a.Share), cmp.Compare(a.Workflow+a.Job+a.Name, b.Workflow+b.Job+b.Name))
	})
	r.Look = look(r)
	return r
}

// enough is how many runs it takes to say something of a job.
const enough = 5

// look says what stands out, by rules a reader can check in the tables.
func look(r Report) []string {
	var out []string
	small := map[string][]string{}
	for _, j := range r.Jobs {
		if j.Runs < enough {
			continue
		}
		if j.parts && j.Setup >= 0.5 {
			small[j.Workflow] = append(small[j.Workflow], j.Name)
		}
		if j.Wait.Half >= 30*time.Second && j.Wait.Half*5 >= j.Took.Half {
			out = append(out, fmt.Sprintf("%s waits for a machine: %s in half its runs or more, to run for %s.", j.Name, j.Wait.Half.Round(time.Second), j.Took.Half.Round(time.Second)))
		}
	}
	for _, w := range r.Workflows {
		switch names := small[w.Name]; {
		case len(names) > 1:
			out = append(out, fmt.Sprintf("%d jobs of %s spend half their time or more on setup and cleaning up (%s): as one job they would do that once.", len(names), w.Name, list(names)))
		case len(names) == 1:
			out = append(out, fmt.Sprintf("%s spends half its time or more on setup and cleaning up.", names[0]))
		}
	}
	for _, p := range r.Parts {
		// Twice as slow, and by enough to notice.
		if n := runsOf(r, p); n >= enough && p.Share >= 0.05 && p.Took.Most >= 2*p.Took.Half && p.Took.Most-p.Took.Half >= 30*time.Second {
			out = append(out, fmt.Sprintf("%q in %s varies: half its runs take %s or less, the slow ones %s or more.", p.Name, p.Job, p.Took.Half.Round(time.Second), p.Took.Most.Round(time.Second)))
		}
	}
	return out
}

func runsOf(r Report, p PartTimes) int {
	i := slices.IndexFunc(r.Jobs, func(j JobTimes) bool { return j.Workflow == p.Workflow && j.Name == p.Job })
	return r.Jobs[i].Runs
}

func list(names []string) string {
	if len(names) > 4 {
		return fmt.Sprintf("%s, %s, %s and %d more", names[0], names[1], names[2], len(names)-3)
	}
	s := names[0]
	for _, n := range names[1:] {
		s += ", " + n
	}
	return s
}
