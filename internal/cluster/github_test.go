package cluster

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/fleet"
	"github.com/nesty92/fleetci/internal/github"
	"github.com/nesty92/fleetci/internal/usage"
)

// TestAGitHubJobOnAFleet takes a job GitHub queued to its end with the
// parts "fleetci controller" puts together: GitHub's dispatcher over the
// fleet's capacity, with a usage recorder. The worker is the test's.
func TestAGitHubJobOnAFleet(t *testing.T) {
	prev := usage.Default()
	usage.SetDefault(usage.NewRecorder("", hclog.NewNullLogger()))
	t.Cleanup(func() { usage.SetDefault(prev) })

	var over atomic.Bool
	var removed atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := "queued"
		if over.Load() {
			status = "completed"
		}
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/actions/runs"):
			fmt.Fprintf(w, `{"workflow_runs":[{"id":7,"status":%q}]}`, status)
		case strings.HasSuffix(p, "/runs/7/jobs"):
			fmt.Fprintf(w, `{"jobs":[{"id":1,"run_id":7,"name":"build","status":%q,"labels":["fleetci-small"]}]}`, status)
		case strings.HasSuffix(p, "/generate-jitconfig"):
			fmt.Fprint(w, `{"runner":{"id":3},"encoded_jit_config":"jit"}`)
		case strings.Contains(p, "/actions/jobs/"):
			fmt.Fprintf(w, `{"id":1,"run_id":7,"name":"build","status":%q}`, status)
		case r.Method == http.MethodDelete:
			removed.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			fmt.Fprint(w, `{"id":3,"busy":true}`)
		}
	}))
	defer gh.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newTestFleet(t)
	ready := Report{State: Ready, Room: map[string]int{"small": 1}}
	f.report(t, ready)
	cfg := github.Config{Repos: []string{"o/r"}, TokenFile: token, APIURL: gh.URL,
		PollInterval: fleet.Duration(20 * time.Millisecond), NameByJob: true, HandOverIdle: true}
	d, err := github.New(t.Context(), cfg, f.c.Capacity(), f.c.GitHubStart(cfg), hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// The worker boots the VM, runs the job it is then given, and ends it.
	l := f.watch(t, "")
	for len(l.Assignments) == 0 {
		l = f.watch(t, l.Rev)
	}
	say := func(phase, took string) {
		ready.Assignments = []AssignmentStatus{{ID: l.Assignments[0].ID, Class: "small", Phase: phase, VM: "vm-1", Instance: "10.0.0.2", Took: took}}
		f.report(t, ready)
	}
	say(PhaseReady, "")
	for l.Assignments[0].Run == nil {
		l = f.watch(t, l.Rev)
	}
	if run := l.Assignments[0].Run.GitHub; run == nil || run.JITConfig != "jit" {
		t.Fatalf("the worker was given %+v", l.Assignments[0].Run)
	}
	say(PhaseRunning, "build")
	over.Store(true)
	say(PhaseSucceeded, "build")
	for wait := time.Now().Add(10 * time.Second); removed.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatal("the job's runner was not removed after it")
		}
	}
}
