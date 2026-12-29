package github

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/testhistory"
	"github.com/nesty92/fleetci/internal/testjob"
	"github.com/nesty92/fleetci/internal/testselect"
	"github.com/nesty92/fleetci/internal/vmjob/vmjobtest"
)

// A job's reports are read off its VM over SSH, and kept as the job GitHub
// says the runner took; a fork's, and a deleted fork's, not as the
// project's own.
func TestKeepTests(t *testing.T) {
	for head, trusted := range map[string]bool{"o/r": true, "evil/r": false, "": false} {
		t.Run("from "+head, func(t *testing.T) {
			t.Parallel()
			vm := vmjobtest.New(t)
			dir := vm.Path("actions-runner-2.9", "_work", "r", "r")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "report.xml"), []byte(`<testsuite><testcase classname="C" name="t"><failure/></testcase></testsuite>`), 0o644); err != nil {
				t.Fatal(err)
			}
			d := testsGitHub(t, map[string]any{"event": "pull_request", "head_branch": "topic", "head_repository": repoNamed(head)})
			file := d.cfg.TestsFile
			d.keepTests(t.Context(), vmConn(t, vm.Addr), "o/r", job{ID: 1, RunID: 60}, "runner-a", nil, true, time.Minute, hclog.NewNullLogger())

			all, err := file.Read(t.Context(), testhistory.Query{Forks: true})
			if err != nil || len(all.Tests) != 1 || all.Tests[0].Job != "test" || all.Tests[0].Failing != 1 {
				t.Fatalf("kept %+v, %v", all, err)
			}
			own, err := file.Read(t.Context(), testhistory.Query{})
			if err != nil || (len(own.Tests) == 1) != trusted {
				t.Errorf("counted as the project's own: %v, want %v (%v)", len(own.Tests) == 1, trusted, err)
			}
		})
	}
}

func repoNamed(n string) any {
	if n == "" {
		return nil
	}
	return map[string]any{"full_name": n}
}

// testsGitHub is a dispatcher whose GitHub has run 60 as given. The runner
// started for job 1, runner-a, took job 2, "test".
func testsGitHub(t *testing.T, run map[string]any) *Dispatcher {
	t.Helper()
	mux := http.NewServeMux()
	for path, v := range map[string]any{
		"jobs/1":       map[string]any{"id": 1, "name": "other", "run_id": 60, "runner_name": "runner-b"},
		"runs/60/jobs": map[string]any{"jobs": []any{map[string]any{"id": 2, "name": "test", "run_id": 60, "runner_name": "runner-a"}}},
		"runs/60":      run,
	} {
		mux.HandleFunc("GET /repos/o/r/actions/"+path, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, v) })
	}
	mux.HandleFunc("GET /repos/o/r", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"id": 9, "default_branch": "main"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: token, APIURL: srv.URL, TestsFile: testhistory.File(filepath.Join(t.TempDir(), "tests.db")), SkipTests: testjob.On}, &fakeBackend{}, nil, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A job on main asks through its hook and is told to record; what it learned
// is what a pull request's job of the same name then skips by. A fork's main
// teaches nothing, and a job with its own container or path gets nothing.
func TestSkipTestsFromMainToAPullRequest(t *testing.T) {
	if _, err := testselect.Kit("x86_64", testselect.Record, nil, nil); err != nil {
		t.Skip(err) // built without go generate
	}
	var e testselect.Evidence
	e.Tests = []string{"t.py::a"}
	var evidence bytes.Buffer
	if err := e.Write(&evidence); err != nil {
		t.Fatal(err)
	}
	const message = "[INFO Worker] Job message:\n {\"jobDisplayName\": \"test\"}\n"
	run := func(event, branch, head string) map[string]any {
		return map[string]any{"event": event, "head_branch": branch, "head_repository": repoNamed(head)}
	}
	file := testhistory.File(filepath.Join(t.TempDir(), "tests.db"))
	for _, tc := range []struct {
		name, log string
		run       map[string]any
		env       []string
		passed    bool
		mode      string // the job gets
		keeps     bool   // evidence, after it
	}{
		{"a pull request before any evidence", message, run("pull_request", "topic", "o/r"), nil, true, "", false},
		{"main, failed", message, run("push", "main", "o/r"), nil, false, "record", false},
		{"a fork's pull request from its main", message, run("pull_request", "main", "evil/r"), nil, true, "", false},
		{"main in a container", message + `{"jobContainer": "node:22"}`, run("push", "main", "o/r"), nil, true, "", false},
		{"main with a path the hook can't see", message + `"PYTHONPATH"`, run("push", "main", "o/r"), nil, true, "", false},
		{"main with no log", "", run("push", "main", "o/r"), nil, true, "", false},
		{"main", message + `"PYTHONPATH"`, run("push", "main", "o/r"), []string{"PYTHONPATH=/own"}, true, "record", true},
		{"a pull request", message, run("pull_request", "topic", "o/r"), nil, true, "select", true},
		{"the merge queue", message, run("merge_group", "gh-readonly-queue/main/pr-1", "o/r"), nil, true, "", true},
		{"fleetci's merge queue", message, run("push", "fleetci-queue/main/1-abc", "o/r"), nil, true, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testsGitHub(t, tc.run)
			d.cfg.TestsFile = file
			vm := vmjobtest.New(t)
			conn := vmConn(t, vm.Addr)
			for _, p := range []string{"_diag", ".fleetci/tests-ask"} {
				if err := os.MkdirAll(vm.Path(p), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.log != "" {
				_ = os.WriteFile(vm.Path("_diag", "Worker_1.log"), []byte(tc.log), 0o644)
			}
			hook, env := vm.Path("fleetci-job-started.sh"), vm.Path("github.env")
			if err := os.WriteFile(hook, []byte(testsAskHook+testsTakeHook), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			given := d.giveTests(ctx, conn, "o/r", 1, "runner-a", failureLog(t))
			cmd := exec.Command("sh", "-e", hook)
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + vm.Home, "GITHUB_ENV=" + env, "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=60"}, tc.env...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the hook: %v %s", err, out)
			}
			got, _ := os.ReadFile(env)
			want := ""
			if tc.mode != "" {
				want = "PYTHONPATH=" + vm.Path(".fleetci", "tests")
				if tc.env != nil {
					want += ":/own"
				}
				want += "\n"
			}
			if string(got) != want {
				t.Fatalf("the job's environment got %q, want %q", got, want)
			}
			dir := func(f string) string { return vm.Path(".fleetci", "tests", f) }
			if tc.mode != "" {
				if m, _ := os.ReadFile(dir("mode")); string(m) != tc.mode {
					t.Fatalf("mode %q, want %q", m, tc.mode)
				}
				// The job's pytest, as its adapter does.
				if tc.mode == "record" {
					_ = os.WriteFile(dir("recorded"), evidence.Bytes(), 0o644)
				} else {
					if b, _ := os.ReadFile(dir("evidence")); !bytes.Equal(b, evidence.Bytes()) {
						t.Error("not main's evidence")
					}
					_ = os.WriteFile(dir("decision-1.json"), []byte(`{"tests":10,"skip":7}`), 0o644)
				}
			}
			if tc.mode == "" {
				cancel()
			}
			d.keepTests(t.Context(), conn, "o/r", job{ID: 1, RunID: 60}, "runner-a", given, tc.passed, time.Minute, failureLog(t))
			kept, err := file.Evidence(t.Context(), testhistory.Job{Forge: "github", Project: "o/r", Name: "test"}, time.Unix(0, 0))
			if err != nil || (kept != nil) != tc.keeps {
				t.Errorf("evidence kept: %v, want %v (%v)", kept != nil, tc.keeps, err)
			}
		})
	}
}
