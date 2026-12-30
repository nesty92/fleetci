package gitlab

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"gitlab.com/gitlab-org/gitlab-runner/common"

	"github.com/nesty92/fleetci/internal/mergequeue"
	"github.com/nesty92/fleetci/internal/testhistory"
	"github.com/nesty92/fleetci/internal/testjob"
)

// testsMount is what a job gets to skip tests by, in its containers.
const testsMount = "/fleetci-tests"

// testsDir is the same on the job's VM.
func testsDir(b *common.Build) string { return fmt.Sprintf("/tmp/fleetci-tests-%d", b.ID) }

// giveTests puts what the job's test tools skip tests by on its VM, or
// returns nil: then every test runs.
func (e *executor) giveTests(options common.ExecutorPrepareOptions, ref *acquisitionRef) *testjob.Kit {
	if options.Config == nil || options.Config.Docker == nil || ref.conn == nil {
		return nil
	}
	kit, err := e.p.skipTests.For(options.Context, e.p.testsFile, testsJob(options.Build))
	if err == nil && kit != nil {
		var sh testhistory.Shell
		if sh, err = vmShell(options.Context, ref); err == nil {
			err = kit.Install(options.Context, sh, testsDir(options.Build))
		}
	}
	if err != nil {
		options.Build.Log().WithError(err).Warn("Every test runs")
		return nil
	}
	return kit
}

// withTests gives the job's containers the kit. The path is set by a script
// that runs in the container, before the job's own: there it adds to what the
// image or the job set, where a variable would replace it.
func withTests(options common.ExecutorPrepareOptions, kit *testjob.Kit) common.ExecutorPrepareOptions {
	if kit == nil {
		return options
	}
	options = withVolumes(options, []string{testsDir(options.Build) + ":" + testsMount})
	cfg := *options.Config
	cfg.PreBuildScript = strings.TrimPrefix(cfg.PreBuildScript+"\n"+`export PYTHONPATH="`+testsMount+`${PYTHONPATH:+:$PYTHONPATH}"`, "\n")
	options.Config = &cfg
	return options
}

// vmShell runs scripts on the job's VM.
func vmShell(ctx context.Context, ref *acquisitionRef) (testhistory.Shell, error) {
	conn, err := ref.conn(ref.vm.ID)
	if err != nil {
		return nil, err
	}
	c, _, err := conn.Client(ctx)
	if err != nil {
		return nil, err
	}
	return testhistory.SSH(c), nil
}

// keepTests keeps what the job's tests did, from the reports it left, and
// what it learned of them, while its containers' volumes are still there:
// Release is too late.
func (e *executor) keepTests(passed bool) {
	b := e.build
	if e.p.testsFile == "" || b == nil {
		return
	}
	ref, ok := b.ExecutorData.(*acquisitionRef)
	if !ok || ref.vm == nil || ref.conn == nil || b.FullProjectDir() == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sh, err := vmShell(ctx, ref)
	if err != nil {
		return
	}
	batch, err := testhistory.Collect(ctx, testhistory.Place{Shell: sh, Dir: b.FullProjectDir(), Job: b.ID, Within: time.Since(e.began)})
	if err != nil {
		b.Log().WithError(err).Warn("The job's test reports weren't read whole")
	}
	job := testsJob(b)
	if ref.tests != nil {
		learned, err := ref.tests.Collect(ctx, sh, testsDir(b))
		if err != nil {
			b.Log().WithError(err).Warn("What the job's tests need isn't kept")
		}
		batch.Choice = learned.Choice
		if kept, err := learned.Keep(ctx, e.p.testsFile, job, passed); err != nil {
			b.Log().WithError(err).Warn("What the job's tests need isn't kept")
		} else if kept {
			b.Log().Info("Kept what each of the job's tests needs")
		}
	}
	if err := e.p.testsFile.Keep(ctx, job.Job, batch); err != nil {
		b.Log().WithError(err).Warn("The job's tests aren't kept")
		return
	}
	b.Log().WithField("tests", len(batch.Results)).WithField("failed", batch.Failed()).WithField("skipped", batch.Choice.Skipped).Info("Kept the job's tests")
}

// testsJob is the job as GitLab's payload has it.
func testsJob(b *common.Build) testjob.Job {
	project := gitlabSet(b, "CI_PROJECT_PATH")
	from := gitlabSet(b, "CI_MERGE_REQUEST_SOURCE_PROJECT_PATH")
	j := gitlabJob(b)
	return testjob.Job{
		Job: testhistory.Job{Forge: "gitlab", Project: cmp.Or(b.JobInfo.ProjectFullPath, project), Name: b.JobInfo.Name, ID: b.ID, Ref: b.GitInfo.Ref,
			// A merge request's pipeline is the project's own when its branch is.
			Trusted: !j.Review || from != "" && from == project,
			Ended:   time.Now()},
		Default: j.Default && !j.Review && !j.Tag,
		Whole:   j.Tag || gitlabSet(b, "CI_MERGE_REQUEST_EVENT_TYPE") == "merge_train" || strings.HasPrefix(b.GitInfo.Ref, mergequeue.Prefix),
	}
}

// gitlabSet is a variable as GitLab set it: before the job's own of the name
// (see gitlabDefaultBranch).
func gitlabSet(b *common.Build, key string) string {
	for _, v := range b.Variables {
		if v.Key == key {
			return v.Value
		}
	}
	return ""
}
