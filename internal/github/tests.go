package github

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/mergequeue"
	"github.com/nesty92/fleetci/internal/proxy"
	"github.com/nesty92/fleetci/internal/testhistory"
	"github.com/nesty92/fleetci/internal/testjob"
)

// testsDir is what a job gets to skip tests by, on its VM.
const testsDir = "$HOME/.fleetci/tests"

// waitTestsScript is waitJobScript for testsAskHook, and answerTestsScript
// its answer: the folder, or nothing.
const (
	waitTestsScript = `t=$HOME/.fleetci/tests-ask
i=0
until [ -s "$t/job" ]; do
  i=$((i+1)); [ $i -lt 1200 ] || exit 3
  sleep 0.1
done
mkdir "$t/decided" 2>/dev/null || exit 4
cat "$t/job"`
	answerTestsScript = `t=$HOME/.fleetci/tests-ask; printf '%%s' "%s" > "$t/done.new" && mv "$t/done.new" "$t/done"`
)

// givenTests is what a job got, known once done is closed.
type givenTests struct {
	done chan struct{}
	job  testjob.Job
	kit  *testjob.Kit
}

// giveTests answers the job's hook with what its test tools skip tests by.
func (d *Dispatcher) giveTests(ctx context.Context, conn *proxy.Conn, repo string, queued int64, runner string, log hclog.Logger) *givenTests {
	g := &givenTests{done: make(chan struct{})}
	go func() {
		defer close(g.done)
		hint, err := onVM(ctx, conn, waitTestsScript, "")
		if err != nil {
			if ctx.Err() == nil {
				log.Info("the job didn't ask which tests to skip: every test runs")
			}
			return
		}
		dir := ""
		if err := func() error {
			j, err := d.testsJob(ctx, repo, queued, runner, strings.TrimSpace(hint))
			if err != nil {
				return err
			}
			kit, err := d.cfg.SkipTests.For(ctx, d.cfg.TestsFile, j)
			if err != nil || kit == nil {
				return err
			}
			c, _, err := conn.Client(ctx)
			if err != nil {
				return err
			}
			if err := kit.Install(ctx, testhistory.SSH(c), testsDir); err != nil {
				return err
			}
			g.job, g.kit, dir = j, kit, testsDir
			return nil
		}(); err != nil && ctx.Err() == nil {
			log.Warn("every test runs", "err", err)
		}
		if _, err := onVM(context.WithoutCancel(ctx), conn, fmt.Sprintf(answerTestsScript, dir), ""); err != nil {
			log.Warn("the job's hook got no answer on its tests; it goes on after a while", "err", err)
		}
	}()
	return g
}

// testsJob is the job the runner took, by GitHub's word; the hook's hint,
// "" when there is none, says where to look, and whether its ref is a tag.
func (d *Dispatcher) testsJob(ctx context.Context, repo string, queued int64, runner, hint string) (testjob.Job, error) {
	jobRepo, j, err := d.runnersJob(ctx, repo, queued, runner, hint)
	if err != nil {
		return testjob.Job{}, err
	}
	out := testjob.Job{Job: testhistory.Job{Forge: "github", Project: jobRepo, Name: j.Name, ID: j.ID, Ended: time.Now()}}
	f, err := d.cacheFacts(ctx, jobRepo, j)
	if err != nil {
		return out, nil // whose code it is isn't known: a fork's, then
	}
	_, _, ref := parseHint(hint)
	out.Ref = f.branch
	// A fork deleted since has no name: that isn't the project's own.
	out.Trusted = f.headRepo != "" && !isFork(f)
	// A merge queue's run is the last before the default branch: GitHub's own,
	// or fleetci's.
	out.Whole = ref.tag || f.event == "merge_group" || f.event == "release" || strings.HasPrefix(f.branch, mergequeue.Prefix)
	out.Default = f.branch == f.defaultBranch && slices.Contains([]string{"push", "schedule", "workflow_dispatch"}, f.event)
	return out, nil
}

// keepTests keeps what the tests of the job that just ended did, from the
// reports it left on its VM, and what it learned of them. The job's result is
// GitHub's already; only the VM waits. queued is the job the runner was
// started for, and given, if not nil, what the one it took got.
func (d *Dispatcher) keepTests(ctx context.Context, conn *proxy.Conn, repo string, queued job, runner string, given *givenTests, passed bool, took time.Duration, log hclog.Logger) {
	c, _, err := conn.Client(ctx)
	if err != nil {
		log.Warn("the job's tests aren't kept", "err", err)
		return
	}
	_, name, _ := strings.Cut(repo, "/")
	sh := testhistory.SSH(c)
	b, err := testhistory.Collect(ctx, testhistory.Place{Shell: sh, Within: took,
		Dir: `"$HOME"/actions-runner-*/_work/` + name + "/" + name})
	if err != nil {
		log.Warn("the job's test reports weren't read whole", "err", err)
	}
	var j testjob.Job
	if given != nil {
		select {
		case <-given.done:
			j = given.job
		default: // still waiting for a hook that never asked
		}
	}
	if j.ID == 0 {
		// The runner may have taken another job than the one it was started for.
		if j, err = d.testsJob(ctx, repo, queued.ID, runner, fmt.Sprintf("%s %d", repo, queued.RunID)); err != nil {
			log.Warn("the job's tests aren't kept", "err", err)
			return
		}
	} else {
		j.Ended = time.Now()
		learned, err := given.kit.Collect(ctx, sh, testsDir)
		if err != nil {
			log.Warn("what the job's tests need isn't kept", "err", err)
		}
		b.Choice = learned.Choice
		if kept, err := learned.Keep(ctx, d.cfg.TestsFile, j, passed); err != nil {
			log.Warn("what the job's tests need isn't kept", "err", err)
		} else if kept {
			log.Info("kept what each of the job's tests needs")
		}
	}
	if err := d.cfg.TestsFile.Keep(ctx, j.Job, b); err != nil {
		log.Warn("the job's tests aren't kept", "err", err)
		return
	}
	log.Info("job tests", "tests", len(b.Results), "failed", b.Failed(), "skipped", b.Choice.Skipped, "of", b.Choice.Tests, "mode", b.Choice.Mode, "notes", b.Notes)
}
