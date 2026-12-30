package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
)

func TestRefusesFork(t *testing.T) {
	for _, tc := range []struct {
		mode, event, head string
		private, down     bool
		want              bool
	}{
		{event: "pull_request", head: "evil/r", want: true},
		{event: "pull_request", want: true}, // the fork was deleted
		{event: "pull_request_target", head: "evil/r", want: true},
		{event: "pull_request", head: "O/R"},
		{event: "push", head: "o/r"},
		{event: "pull_request", head: "evil/r", private: true},
		{event: "pull_request", head: "evil/r", private: true, mode: ForksRefuse, want: true},
		{event: "pull_request", head: "evil/r", mode: ForksAllow},
		{event: "pull_request", head: "evil/r", down: true}, // the VM decides
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case tc.down:
				http.Error(w, "down", http.StatusBadGateway)
			case r.URL.Path == "/repos/o/r":
				writeJSON(w, map[string]any{"id": 1, "private": tc.private})
			default:
				writeJSON(w, map[string]any{"event": tc.event, "head_branch": "b", "head_repository": repoNamed(tc.head)})
			}
		}))
		d := &Dispatcher{cfg: Config{ForkJobs: tc.mode}, gh: newClient(srv.URL, staticToken("t"), srv.Client())}
		if got := d.refusesFork(t.Context(), "o/r", job{ID: 1, RunID: 2}); got != tc.want {
			t.Errorf("%+v: refused %v", tc, got)
		}
		srv.Close()
	}
}

// A refused job gets no VM, however often it is offered.
func TestForkGetsNoVM(t *testing.T) {
	d := testsGitHub(t, map[string]any{"event": "pull_request", "head_branch": "b", "head_repository": repoNamed("evil/r")})
	d.classes, d.defaultClass = []string{"small"}, "small"
	j := job{ID: 1, RunID: 60, Status: "queued", Labels: []string{"fleetci"}}
	for range 5 {
		d.offer(t.Context(), "o/r", j, "poll")
		d.wg.Wait()
		d.taken[1].retryAt = time.Time{}
	}
	if a := d.taken[1]; a.serves != 1 {
		t.Errorf("served %d times", a.serves)
	}
}

// The hook as the runner runs it, below a process named Runner.Worker: a job
// it lets run goes on to the next steps, and one it refuses never does, not
// even to those that run always.
func TestForksHook(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip(err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip(err)
	}
	event := func(head any, private bool) string {
		b, _ := json.Marshal(map[string]any{"repository": map[string]any{"full_name": "o/r", "private": private},
			"pull_request": map[string]any{"title": `"private": true, "full_name": "o/r"`, "head": map[string]any{"repo": head}}})
		return string(b)
	}
	fork, own := map[string]any{"full_name": "evil/r"}, map[string]any{"full_name": "O/r"}
	for _, tc := range []struct {
		name, mode, on, event string
		noNode                bool
		runs                  bool
	}{
		{name: "own", on: "pull_request", event: event(own, false), runs: true},
		{name: "a fork", on: "pull_request", event: event(fork, false)},
		{name: "a fork, on target", on: "pull_request_target", event: event(fork, false)},
		{name: "a deleted fork", on: "pull_request", event: event(nil, false)},
		{name: "a fork of a private repo", on: "pull_request", event: event(fork, true), runs: true},
		{name: "a fork of a private repo, refused", mode: ForksRefuse, on: "pull_request", event: event(fork, true)},
		{name: "own, in refuse", mode: ForksRefuse, on: "pull_request", event: event(own, true), runs: true},
		{name: "no event", on: "pull_request"},
		{name: "half an event", on: "pull_request", event: `{"repository":{"private":true}}`, mode: ForksRefuse},
		{name: "a push", on: "push", event: `{}`, runs: true},
		{name: "a push, without node", on: "push", event: `{}`, noNode: true, runs: true},
		{name: "own, without node", on: "pull_request", event: event(own, false), noNode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			at := func(p string) string { return filepath.Join(dir, p) }
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.MkdirAll(at("externals/node24/bin"), 0o755))
			// One for another libc comes first, and doesn't start.
			must(os.MkdirAll(at("externals/node20_alpine/bin"), 0o755))
			must(os.WriteFile(at("externals/node20_alpine/bin/node"), []byte("not a program"), 0o755))
			if !tc.noNode {
				must(os.Symlink(node, at("externals/node24/bin/node")))
			}
			must(os.WriteFile(at("event.json"), []byte(tc.event), 0o644))
			must(os.WriteFile(at("hook.sh"), []byte(forksHook(tc.mode)+"echo hook-done\n"), 0o755))
			// The process's name is its file's.
			must(os.Symlink(bash, at("Runner.Worker")))
			t.Cleanup(func() { _ = exec.Command("pkill", "-9", "-f", at("hook.sh")).Run() })
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, at("Runner.Worker"), "-c", `bash -e "$0"; echo always`, at("hook.sh"))
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_EVENT_NAME=" + tc.on, "GITHUB_EVENT_PATH=" + at("event.json")}
			cmd.WaitDelay = time.Second // the hook stays behind, holding its output
			b, _ := cmd.CombinedOutput()
			out := string(b)
			if ctx.Err() != nil {
				t.Fatalf("not stopped: %s", out)
			}
			if tc.runs != (strings.Contains(out, "hook-done") && strings.Contains(out, "always")) || !tc.runs && strings.Contains(out, "always") {
				t.Errorf("want it to run: %v; got %q", tc.runs, out)
			}
			if !tc.runs && !strings.Contains(out, "fleetci doesn't run") {
				t.Errorf("not told why: %q", out)
			}
		})
	}
}

func TestForkJobsSetting(t *testing.T) {
	if s := vmScript("", CacheStore{}, false, false, ForksAllow); strings.Contains(s, "fork_jobs") {
		t.Error("allowed, and the VM still refuses")
	}
	if s := vmScript("", CacheStore{}, false, true, ""); strings.Index(s, "fork_jobs") > strings.Index(s, "tests-ask/") && strings.Contains(s, "tests-ask/") {
		t.Error("another hook comes before the refusal")
	}
	tok := filepath.Join(t.TempDir(), "t")
	_ = os.WriteFile(tok, []byte("t"), 0o600)
	if _, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tok, ForkJobs: "never"}, &fakeBackend{}, nil, hclog.NewNullLogger()); err == nil {
		t.Error("took fork_jobs = never")
	}
}
