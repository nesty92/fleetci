package gitlab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker"

	"github.com/nesty92/fleetci/internal/testhistory"
	"github.com/nesty92/fleetci/internal/testjob"
)

// A fork's merge request isn't the project's own code, whatever the job's
// own variables say.
func TestTestsJobTrusts(t *testing.T) {
	mr := []string{"+refs/merge-requests/3/head:refs/remotes/mr"}
	project := spec.Variable{Key: "CI_PROJECT_PATH", Value: "g/p"}
	from := func(p string) spec.Variable {
		return spec.Variable{Key: "CI_MERGE_REQUEST_SOURCE_PROJECT_PATH", Value: p}
	}
	for _, tc := range []struct {
		name string
		refs []string
		vars spec.Variables
		want bool
	}{
		{"a branch", nil, spec.Variables{project}, true},
		{"its own merge request", mr, spec.Variables{project, from("g/p")}, true},
		{"a fork's", mr, spec.Variables{project, from("evil/p")}, false},
		{"a fork's that says otherwise", mr, spec.Variables{project, from("evil/p"), from("g/p")}, false},
		{"from who knows where", mr, spec.Variables{project}, false},
	} {
		b := &common.Build{}
		b.JobInfo.ProjectFullPath = "g/p"
		b.GitInfo.Refspecs = tc.refs
		b.Variables = tc.vars
		if j := testsJob(b); j.Trusted != tc.want || j.Project != "g/p" {
			t.Errorf("%s: %+v, want trusted %v", tc.name, j, tc.want)
		}
	}
}

// hookedProvider is the Docker executor with a step before Prepare and one
// at Finish, as fleetci's has.
type hookedProvider struct {
	common.ExecutorProvider
	prepare func(common.ExecutorPrepareOptions) common.ExecutorPrepareOptions
	finish  func(*common.Build, error)
}

type hookedExecutor struct {
	common.Executor
	p     hookedProvider
	build *common.Build
}

func (p hookedProvider) Create() common.Executor {
	return &hookedExecutor{Executor: p.ExecutorProvider.Create(), p: p}
}

func (e *hookedExecutor) Prepare(o common.ExecutorPrepareOptions) error {
	e.build = o.Build
	return e.Executor.Prepare(e.p.prepare(o))
}

func (e *hookedExecutor) Finish(err error) { e.p.finish(e.build, err); e.Executor.Finish(err) }

// here runs scripts on this machine, as a job's VM.
func here(ctx context.Context, script string, in io.Reader, out io.Writer) error {
	c := exec.CommandContext(ctx, "sh", "-c", script)
	c.Stdin, c.Stdout, c.Stderr = in, out, os.Stderr
	return c.Run()
}

func needDocker(t *testing.T) {
	t.Helper()
	if os.Getenv("FLEETCI_TEST_DOCKER") == "" {
		t.Skip("set FLEETCI_TEST_DOCKER=1 to run jobs on this machine's Docker")
	}
	common.AppVersion.Version = RunnerVersion
}

var lastID = time.Now().Unix() * 10

// runJob runs a real job of gitlab-runner's Docker executor, and gives its
// log.
func runJob(t *testing.T, p hookedProvider, image string, script []string, vars ...spec.Variable) (string, error) {
	t.Helper()
	p.ExecutorProvider = docker.NewProvider()
	lastID++
	rc := &common.RunnerConfig{RunnerSettings: common.RunnerSettings{Executor: "docker", Docker: &common.DockerConfig{Image: image}}}
	rc.Docker.PullPolicy = common.StringOrArray{common.PullPolicyIfNotPresent}
	job := spec.Job{ID: lastID, Token: "x", JobInfo: spec.JobInfo{Name: "test", ProjectID: 1, ProjectName: "p", ProjectFullPath: "g/p"},
		GitInfo:   spec.GitInfo{RepoURL: "https://example.invalid/g/p.git", Sha: strings.Repeat("a", 40), Ref: "main"},
		Image:     spec.Image{Name: image},
		Steps:     spec.Steps{{Name: spec.StepNameScript, Timeout: 60, Script: script}},
		Variables: append(spec.Variables{{Key: "GIT_STRATEGY", Value: "none"}, {Key: "CI_PROJECT_PATH", Value: "g/p"}}, vars...),
	}
	data, err := p.Acquire(rc)
	if err != nil {
		t.Fatal(err)
	}
	b, err := common.NewBuild(job, rc, nil, data, p)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	err = b.Run(t.Context(), &common.Config{}, &common.Trace{Writer: &log})
	p.Release(rc, data)
	return log.String(), err
}

// A real job's reports are read at Finish, passed or failed. It needs
// Docker, so it runs only when asked.
func TestCollectFromARealJob(t *testing.T) {
	needDocker(t)
	for _, end := range []string{"exit 0", "exit 1"} {
		var got testhistory.Batch
		var gerr error
		log, err := runJob(t, hookedProvider{
			prepare: func(o common.ExecutorPrepareOptions) common.ExecutorPrepareOptions { return o },
			finish: func(b *common.Build, _ error) {
				got, gerr = testhistory.Collect(context.Background(), testhistory.Place{Shell: here, Dir: b.FullProjectDir(), Job: b.ID, Within: time.Minute})
			},
		}, "node:22-bookworm", []string{
			"git init -q . && echo '<testsuite><testcase name=\"sample\"/></testsuite>' > sample.xml && git add sample.xml",
			`mkdir -p out && echo '<testsuite name="s"><testcase name="t"/><testcase name="u"><failure/></testcase></testsuite>' > out/report.xml`,
			end})
		if (err != nil) != (end == "exit 1") {
			t.Fatalf("%s: the job ended with %v\n%s", end, err, log)
		}
		if gerr != nil || len(got.Results) != 2 || got.Failed() != 1 || len(got.Code) != 40 {
			t.Errorf("%s: %+v, %v", end, got, gerr)
		}
	}
}

// Real jobs, one unchanged command: main's records, and a change's then runs
// only the tests it can affect, by pytest itself. FLEETCI_TEST_PYTEST_IMAGE
// is an image with python, git, pytest and coverage.
func TestSkipTestsInRealJobs(t *testing.T) {
	needDocker(t)
	image := os.Getenv("FLEETCI_TEST_PYTEST_IMAGE")
	if image == "" {
		t.Skip("set FLEETCI_TEST_PYTEST_IMAGE")
	}
	file := testhistory.File(filepath.Join(t.TempDir(), "tests.db"))
	job := func(mode testjob.Mode, def bool, two string) (string, testjob.Learned) {
		j := testjob.Job{Job: testhistory.Job{Forge: "gitlab", Project: "g/p", Name: "test", ID: 1, Trusted: true, Ended: time.Now()}, Default: def}
		var kit *testjob.Kit
		var learned testjob.Learned
		log, _ := runJob(t, hookedProvider{
			prepare: func(o common.ExecutorPrepareOptions) common.ExecutorPrepareOptions {
				var err error
				if kit, err = mode.For(t.Context(), file, j); err != nil {
					t.Fatal(err)
				}
				if kit == nil {
					return o
				}
				if err := kit.Install(t.Context(), here, testsDir(o.Build)); err != nil {
					t.Fatal(err)
				}
				return withTests(o, kit)
			},
			finish: func(b *common.Build, jerr error) {
				if kit == nil {
					return
				}
				var err error
				if learned, err = kit.Collect(context.Background(), here, testsDir(b)); err != nil {
					t.Error(err)
				}
				if _, err := learned.Keep(context.Background(), file, j, jerr == nil); err != nil {
					t.Error(err)
				}
			},
		}, image, []string{
			"git init -q .; mkdir -p lib",
			"printf 'def one():\\n    return 1\\n\\ndef two():\\n    return " + two + "\\n' > lib/app.py",
			"printf 'import app\\ndef test_one(): assert app.one() == 1\\ndef test_two(): assert app.two() == 2\\n' > test_app.py",
			// The folder it is in is gone: recording must not break its open.
			"printf 'import os\\ndef test_gone(tmp_path, monkeypatch):\\n    monkeypatch.chdir(tmp_path)\\n    os.rmdir(str(tmp_path))\\n    open(\"/etc/hostname\").close()\\n' > test_gone.py",
			"git add .",
			"python -m pytest -v",
		}, spec.Variable{Key: "PYTHONPATH", Value: "lib"}) // which fleetci has to keep
		return log, learned
	}
	log, _ := job(testjob.On, false, "2")
	if !strings.Contains(log, "3 passed") {
		t.Fatalf("a change before main: %s", log)
	}
	if log, _ = job(testjob.On, true, "2"); !strings.Contains(log, "3 passed") {
		t.Fatalf("main: %s", log)
	}
	log, l := job(testjob.On, false, "3")
	if !strings.Contains(log, "1 failed, 2 deselected") || l.Choice.Tests != 3 || l.Choice.Skipped != 2 {
		t.Fatalf("a change: %+v %s", l.Choice, log)
	}
	log, l = job(testjob.Compare, false, "3")
	if !strings.Contains(log, "1 failed, 2 passed") || l.Choice.Skipped != 2 || len(l.Choice.Wrong) != 0 {
		t.Fatalf("a change, compared: %+v %s", l.Choice, log)
	}
	// The containers' root wrote there; on a VM, sudo removes it.
	_ = exec.Command("docker", "run", "--rm", "-v", "/tmp:/t", image, "sh", "-c", fmt.Sprintf("rm -rf /t/fleetci-tests-%d*", lastID/100)).Run()
}

// What the merge queue merges on has run every test.
func TestQueueRunsEveryTest(t *testing.T) {
	b := &common.Build{}
	for ref, want := range map[string]bool{"fleetci-queue/main/1-abc": true, "topic": false} {
		b.GitInfo.Ref = ref
		if j := testsJob(b); j.Whole != want {
			t.Errorf("%s: whole is %v", ref, j.Whole)
		}
	}
}
