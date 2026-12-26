package github

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/fleet"
	"github.com/nesty92/fleetci/internal/proxy"
	"github.com/nesty92/fleetci/internal/usage"
)

// remoteBackend is a fleet's capacity: its VMs are reached by their
// workers, so the controller has no connection to them.
type remoteBackend struct{ *fakeBackend }

func (remoteBackend) Conn(string) (*proxy.Conn, error) { return nil, nil }

// A fleet's controller has a usage recorder, but no connection to measure
// its jobs over: they run unmeasured.
func TestAJobOnAFleetRunsWithAUsageRecorder(t *testing.T) {
	prev := usage.Default()
	usage.SetDefault(usage.NewRecorder("", hclog.NewNullLogger()))
	t.Cleanup(func() { usage.SetDefault(prev) })

	gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("test-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int32
	start := func(_ context.Context, _ VM, _ string, took func(string)) error {
		took("build")
		ran.Add(1)
		return nil
	}
	backend := &fakeBackend{defaultClass: "2vcpu-1gb"}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL},
		remoteBackend{backend}, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor(t, func() bool { return ran.Load() == 1 })
	waitFor(t, func() bool { backend.mu.Lock(); defer backend.mu.Unlock(); return len(backend.deleted) == 1 })
}
