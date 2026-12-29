package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/cachedisk"
	"github.com/nesty92/fleetci/internal/fleet"
	"github.com/nesty92/fleetci/internal/proxy"
	"github.com/nesty92/fleetci/internal/source"
)

// fakeBackend is a source.Capacity of two classes that creates VMs at once.
type fakeBackend struct {
	defaultClass string

	mu      sync.Mutex
	created []string // classes
	deleted []string // vm ids
	conns   map[string]*proxy.Conn

	createWait time.Duration // before Create answers
	createErr  error
	full       bool // Create waits for room until its context ends

	handOver bool     // HandOver takes VMs
	handed   []string // vm ids
}

func (b *fakeBackend) Classes(context.Context) ([]source.Class, string, error) {
	return []source.Class{{Name: "2vcpu-1gb", Slots: 1}, {Name: "2vcpu-2gb", Slots: 1}}, b.defaultClass, nil
}

func (b *fakeBackend) Reserve(context.Context, string) (source.Reservation, error) {
	return source.Reservation{}, source.ErrNoRoom
}

func (b *fakeBackend) Acquire(context.Context, source.Reservation) (source.VM, error) {
	return source.VM{}, errors.New("no reservations")
}

func (b *fakeBackend) Release(context.Context, source.Reservation) error {
	return errors.New("no reservations")
}

// Conn hands out one connection per vm, never dialed.
func (b *fakeBackend) Conn(id string) (*proxy.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conns == nil {
		b.conns = map[string]*proxy.Conn{}
	}
	if b.conns[id] == nil {
		b.conns[id] = proxy.NewConn(func(context.Context) (proxy.Target, error) {
			return proxy.Target{}, errors.New("fake vm")
		}, hclog.NewNullLogger())
	}
	return b.conns[id], nil
}

func (b *fakeBackend) Create(ctx context.Context, class string) (source.VM, error) {
	if b.full {
		<-ctx.Done()
		return source.VM{}, ctx.Err()
	}
	time.Sleep(b.createWait)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.createErr != nil {
		return source.VM{}, b.createErr
	}
	b.created = append(b.created, class)
	return source.VM{ID: fmt.Sprintf("fleetci-%s-%d", class, len(b.created)), Class: class}, nil
}

func (b *fakeBackend) HandOver(_ context.Context, id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.handOver {
		return false
	}
	b.handed = append(b.handed, id)
	return true
}

func (b *fakeBackend) Delete(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deleted = append(b.deleted, id)
	return nil
}

// fakeGitHub serves one queued run whose jobs ask for various labels.
type fakeGitHub struct {
	t        *testing.T
	polls    atomic.Int32
	mu       sync.Mutex
	jit      map[string][]string // runner name → labels
	names    []string            // runner names, as registered
	taken    atomic.Bool         // the jobs read one by one are in progress
	jobReads atomic.Int32
	removed  []int64
	nextID   int64
	jobsJSON string
	conflict bool // every runner name is registered already
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/actions/runs":
		g.polls.Add(1)
		// The status filter misses the queued run, as GitHub's can.
		if r.URL.Query().Get("status") == "" {
			fmt.Fprint(w, `{"workflow_runs":[{"id":7,"status":"queued"},{"id":6,"status":"completed"}]}`)
		} else {
			fmt.Fprint(w, `{"workflow_runs":[]}`)
		}
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/actions/runs/7/jobs":
		g.mu.Lock()
		jobs := g.jobsJSON
		g.mu.Unlock()
		fmt.Fprint(w, jobs)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/actions/runners/generate-jitconfig":
		var body struct {
			Name   string   `json:"name"`
			Group  int64    `json:"runner_group_id"`
			Labels []string `json:"labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Group != 1 {
			g.t.Errorf("jitconfig body %+v, %v", body, err)
		}
		g.mu.Lock()
		if g.conflict {
			g.mu.Unlock()
			http.Error(w, `{"message":"Already exists - A runner with the name already exists."}`, http.StatusConflict)
			return
		}
		g.nextID++
		id := g.nextID
		g.jit[body.Name] = body.Labels
		g.names = append(g.names, body.Name)
		g.mu.Unlock()
		fmt.Fprintf(w, `{"runner":{"id":%d},"encoded_jit_config":"jit-%s"}`, id, body.Name)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/actions/jobs/"):
		g.jobReads.Add(1)
		status := "queued"
		if g.taken.Load() {
			status = "in_progress"
		}
		fmt.Fprintf(w, `{"id":1,"status":%q}`, status)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/actions/runners":
		// Asked for a runner whose registration was cut off as fleetci stopped.
		list := []map[string]any{}
		g.mu.Lock()
		for i, n := range g.names {
			if id := int64(i + 1); n == r.URL.Query().Get("name") && !slices.Contains(g.removed, id) {
				list = append(list, map[string]any{"id": id, "name": n})
			}
		}
		g.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"runners": list})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/actions/runners/"):
		fmt.Fprint(w, `{"id":1,"busy":true}`)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/o/r/actions/runners/"):
		var id int64
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/runners/"), "%d", &id)
		g.mu.Lock()
		g.removed = append(g.removed, id)
		g.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		g.t.Errorf("unexpected %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func TestDispatcher(t *testing.T) {
	gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci-2vcpu-2gb"]},
	  {"id":2,"name":"lint","status":"queued","labels":["self-hosted","fleetci"]},
	  {"id":3,"name":"hosted","status":"queued","labels":["ubuntu-latest"]},
	  {"id":4,"name":"typo","status":"queued","labels":["fleetci-huge"]},
	  {"id":5,"name":"gpu","status":"queued","labels":["fleetci-2vcpu-2gb","gpu"]},
	  {"id":6,"name":"done","status":"completed","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	backend := &fakeBackend{defaultClass: "2vcpu-1gb"}
	release := make(chan struct{})
	var mu sync.Mutex
	started := map[string]string{} // jit config → vm id
	conns := map[string]*proxy.Conn{}
	start := func(ctx context.Context, vm VM, jit string, took func(string)) error {
		mu.Lock()
		started[jit] = vm.ID
		conns[vm.ID] = vm.Conn
		mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}

	d, err := New(t.Context(), Config{
		Repos:        []string{"o/r"},
		TokenFile:    tokenFile,
		PollInterval: fleet.Duration(20 * time.Millisecond),
		APIURL:       srv.URL,
	}, backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()

	// Several polls see the same queued jobs while their runners start.
	waitFor(t, func() bool { return gh.polls.Load() >= 10 })
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(started) == 2 })

	backend.mu.Lock()
	created := slices.Sorted(slices.Values(backend.created))
	backend.mu.Unlock()
	if !slices.Equal(created, []string{"2vcpu-1gb", "2vcpu-2gb"}) {
		t.Errorf("created %v; want one 2vcpu-1gb (runs-on: fleetci) and one 2vcpu-2gb", created)
	}

	gh.mu.Lock()
	for name, labels := range gh.jit {
		want := []string{"fleetci-2vcpu-2gb"}
		if strings.Contains(name, "2vcpu-1gb") {
			want = []string{"fleetci", "self-hosted"}
		}
		if !slices.Equal(labels, want) {
			t.Errorf("runner %s labels %v; want %v", name, labels, want)
		}
		vm := started["jit-"+name]
		if vm == "" {
			t.Errorf("runner %s never started", name)
			continue
		}
		if want, _ := backend.Conn(vm); conns[vm] == nil || conns[vm] != want {
			t.Errorf("runner %s started without its vm's connection", name)
		}
	}
	gh.mu.Unlock()

	close(release)
	waitFor(t, func() bool { backend.mu.Lock(); defer backend.mu.Unlock(); return len(backend.deleted) == 2 })
	waitFor(t, func() bool { gh.mu.Lock(); defer gh.mu.Unlock(); return len(gh.removed) == 2 })

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestNewChecksConfig(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("x"), 0o600)
	for name, c := range map[string]Config{
		"no repos":     {TokenFile: tokenFile},
		"bad repo":     {Repos: []string{"just-a-name"}, TokenFile: tokenFile},
		"no token":     {Repos: []string{"o/r"}},
		"missing file": {Repos: []string{"o/r"}, TokenFile: tokenFile + ".missing"},
		"cache scheme": {Repos: []string{"o/r"}, TokenFile: tokenFile, CacheURL: "ftp://cache/"},
		"cache quote":  {Repos: []string{"o/r"}, TokenFile: tokenFile, CacheURL: "http://cache/'$(id)"},
		"cache host":   {Repos: []string{"o/r"}, TokenFile: tokenFile, CacheURL: "http:///x"},
	} {
		if _, err := New(t.Context(), c, &fakeBackend{defaultClass: "x"}, nil, hclog.NewNullLogger()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A runner that fails before taking its job is replaced, up to maxTries.
func TestDispatcherRetriesFailedRunner(t *testing.T) {
	defer func(p time.Duration) { retryPause = p }(retryPause)
	retryPause = 10 * time.Millisecond

	gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)

	var starts atomic.Int32
	start := func(context.Context, VM, string, func(string)) error {
		starts.Add(1)
		return fmt.Errorf("download failed")
	}
	backend := &fakeBackend{defaultClass: "2vcpu-1gb"}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL},
		backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()

	waitFor(t, func() bool { return starts.Load() == maxTries })
	waitFor(t, func() bool { return gh.polls.Load() > 40 })
	cancel()
	<-done
	if n := starts.Load(); n != maxTries {
		t.Errorf("%d runners started; want %d", n, maxTries)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.deleted) != maxTries {
		t.Errorf("%d vms removed; want %d", len(backend.deleted), maxTries)
	}
}

// A job's pickup is told once, from GitHub queuing it to fleetci first
// taking it, however many runners it then takes.
func TestDispatcherTellsAJobsPickupOnce(t *testing.T) {
	defer func(p time.Duration) { retryPause = p }(retryPause)
	retryPause = 10 * time.Millisecond

	created := time.Now().Add(-7 * time.Second).UTC().Format(time.RFC3339)
	gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"],"created_at":"` + created + `"}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)

	var starts atomic.Int32
	start := func(context.Context, VM, string, func(string)) error {
		starts.Add(1)
		return fmt.Errorf("download failed")
	}
	var mu sync.Mutex
	var told []string
	pickup := func(class, via string, wait time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, fmt.Sprintf("%s %s %v", class, via, wait >= 6*time.Second && wait < time.Minute))
	}
	backend := &fakeBackend{defaultClass: "2vcpu-1gb"}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL, Pickup: pickup},
		backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	waitFor(t, func() bool { return starts.Load() == maxTries })
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 1 || told[0] != "2vcpu-1gb poll true" {
		t.Errorf("pickups told: %q, want one, by poll, of about 7s", told)
	}
}

// A job's next runner is not started once another runner has taken it.
func TestDispatcherSkipsAJobTakenElsewhere(t *testing.T) {
	defer func(p time.Duration) { retryPause = p }(retryPause)
	retryPause = 10 * time.Millisecond

	var gh *fakeGitHub
	var starts atomic.Int32
	start := func(context.Context, VM, string, func(string)) error {
		// The first runner took another job: this one, meanwhile, went to a
		// runner of another.
		starts.Add(1)
		gh.taken.Store(true)
		return nil
	}
	gh = &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)
	backend := &fakeBackend{defaultClass: "2vcpu-1gb"}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL},
		backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	waitFor(t, func() bool { return gh.jobReads.Load() >= 2 })
	cancel()
	<-done
	if n := starts.Load(); n != 1 {
		t.Errorf("%d runners started; want 1", n)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.created) != len(backend.deleted) {
		t.Errorf("%d vms created, %d removed", len(backend.created), len(backend.deleted))
	}
}

// A job that leaves the queue while it waits for room gets no VM.
func TestDispatcherStopsWaitingForAJobTakenElsewhere(t *testing.T) {
	gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)
	backend := &fakeBackend{defaultClass: "2vcpu-1gb", full: true}
	start := func(context.Context, VM, string, func(string)) error {
		t.Error("a runner started")
		return nil
	}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL},
		backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	waiting := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.taken[1] != nil && d.taken[1].unwait != nil
	}
	waitFor(t, waiting)
	gh.mu.Lock()
	gh.jobsJSON = `{"jobs":[]}`
	gh.mu.Unlock()
	waitFor(t, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.taken[1] != nil && !d.taken[1].running
	})
	cancel()
	<-done
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.created) != 0 {
		t.Errorf("%d vms created", len(backend.created))
	}
}

// With runners named after their jobs, a name another controller's runner
// holds already ends the wait for a VM at once: the job is that runner's,
// and a VM booted for it would only be deleted.
func TestDispatcherTakesNoVMForAJobAnotherControllerHolds(t *testing.T) {
	gh := &fakeGitHub{t: t, jit: map[string][]string{}, conflict: true, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)
	// Create waits until its context ends, as for a VM still booting.
	backend := &fakeBackend{defaultClass: "2vcpu-1gb", full: true}
	start := func(context.Context, VM, string, func(string)) error {
		t.Error("a runner started")
		return nil
	}
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL, NameByJob: true},
		backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	waitFor(t, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		a := d.taken[1]
		return a != nil && !a.running && !a.retryAt.IsZero()
	})
	cancel()
	<-done
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.created) != 0 {
		t.Errorf("%d vms created", len(backend.created))
	}
}

// runOne serves one queued job on backend until wait holds, and returns
// the fake GitHub it talked to.
func runOne(t *testing.T, backend *fakeBackend, start StartFunc, wait func(*fakeGitHub) bool) *fakeGitHub {
	t.Helper()
	gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
	  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
	]}`}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(5 * time.Millisecond), APIURL: srv.URL},
		backend, start, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	waitFor(t, func() bool { gh.mu.Lock(); defer gh.mu.Unlock(); return wait(gh) })
	cancel()
	<-done
	return gh
}

// A runner registered while its VM was taken is removed when no VM came.
func TestDispatcherRemovesRunnerWithoutVM(t *testing.T) {
	backend := &fakeBackend{defaultClass: "2vcpu-1gb", createErr: errors.New("no room")}
	start := func(context.Context, VM, string, func(string)) error {
		t.Error("a runner started without a vm")
		return nil
	}
	gh := runOne(t, backend, start, func(g *fakeGitHub) bool { return g.nextID >= 2 && len(g.removed) >= 2 })
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if int64(len(gh.removed)) < gh.nextID-1 {
		t.Errorf("%d runners registered, %d removed", gh.nextID, len(gh.removed))
	}
}

// A registration older than registrationFresh by the time its VM comes is
// replaced by a new one, and the runner starts on that.
func TestDispatcherRegistersAgainAfterLongWait(t *testing.T) {
	defer func(f time.Duration) { registrationFresh = f }(registrationFresh)
	registrationFresh = 20 * time.Millisecond

	backend := &fakeBackend{defaultClass: "2vcpu-1gb", createWait: 100 * time.Millisecond}
	jits := make(chan string, 4)
	release := make(chan struct{})
	start := func(ctx context.Context, _ VM, jit string, _ func(string)) error {
		jits <- jit
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}
	gh := runOne(t, backend, start, func(g *fakeGitHub) bool { return len(jits) == 1 })
	close(release)
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if gh.nextID != 2 || len(gh.removed) < 1 || gh.removed[0] != 1 {
		t.Fatalf("registered %d, removed %v; want the first removed and a second registered", gh.nextID, gh.removed)
	}
	if jit := <-jits; jit != "jit-"+gh.names[1] {
		t.Errorf("runner started with %q; want the second registration's, %q", jit, "jit-"+gh.names[1])
	}
}

// GitHub's architecture labels are served by a class of that architecture.
func TestClassForArchLabels(t *testing.T) {
	d := &Dispatcher{
		cfg:          Config{LabelPrefix: "fleetci"},
		defaultClass: "small",
		classes:      []string{"small", "arm", "cloud"},
		arches:       arches([]source.Class{{Name: "small", Arch: "amd64"}, {Name: "arm", Arch: "arm64"}, {Name: "cloud"}}),
		log:          hclog.NewNullLogger(),
		warned:       map[int64]bool{},
	}
	for i, c := range []struct {
		labels []string
		class  string
	}{
		{[]string{"self-hosted", "Linux", "X64", "fleetci"}, "small"},
		{[]string{"self-hosted", "linux", "ARM64", "fleetci-arm"}, "arm"},
		{[]string{"fleetci-arm", "x64"}, ""},
		{[]string{"fleetci", "arm64"}, ""},
		{[]string{"fleetci-cloud", "X64"}, ""}, // its architecture isn't known
		{[]string{"fleetci-cloud", "self-hosted"}, "cloud"},
		{[]string{"fleetci", "macOS"}, ""},
	} {
		class, ok := d.classFor("o/r", job{ID: int64(i), Labels: c.labels})
		if ok != (c.class != "") || class != c.class && ok {
			t.Errorf("%v: class %q, %v; want %q", c.labels, class, ok, c.class)
		}
	}
}

func TestNewCacheURLGetsTrailingSlash(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte("x"), 0o600)
	d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, CacheURL: "http://10.0.0.5:3000"}, &fakeBackend{defaultClass: "x"}, nil, hclog.NewNullLogger())
	if err != nil {
		t.Fatal(err)
	}
	if d.cfg.CacheURL != "http://10.0.0.5:3000/" {
		t.Errorf("cache_url %q", d.cfg.CacheURL)
	}
}

// fleetci stopping leaves a runner that took its job to the next fleetci:
// its VM is handed over, not removed, and the runner stays registered. One
// that took no job yet goes with its VM.
func TestStoppingHandsOverOnlyARunnerWithAJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		took   bool
		handed bool
	}{
		{"with a job", true, true},
		{"before its job", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
			  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
			]}`}
			srv := httptest.NewServer(gh)
			defer srv.Close()
			tokenFile := filepath.Join(t.TempDir(), "token")
			_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)
			running := make(chan struct{}, 1)
			start := func(ctx context.Context, _ VM, _ string, took func(string)) error {
				if tc.took {
					took("build")
				}
				running <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			backend := &fakeBackend{defaultClass: "2vcpu-1gb", handOver: true}
			d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(time.Hour), APIURL: srv.URL},
				backend, start, hclog.NewNullLogger())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			<-running
			cancel()
			<-done

			backend.mu.Lock()
			handed, deleted := len(backend.handed), len(backend.deleted)
			backend.mu.Unlock()
			gh.mu.Lock()
			removed := len(gh.removed)
			gh.mu.Unlock()
			if tc.handed && (handed != 1 || deleted != 0 || removed != 0) {
				t.Fatalf("handed %d, vms removed %d, runners removed %d; want the vm handed over and the runner left", handed, deleted, removed)
			}
			if !tc.handed && (handed != 0 || deleted != 1 || removed != 1) {
				t.Fatalf("handed %d, vms removed %d, runners removed %d; want both removed", handed, deleted, removed)
			}
		})
	}
}

// cacheBackend is a fakeBackend whose VMs have cache disks.
type cacheBackend struct {
	fakeBackend
	events []string // DropCache and Delete, in order
}

func (b *cacheBackend) HasCache(string) bool { return true }
func (b *cacheBackend) AttachCache(context.Context, string, cachedisk.Scope) (*cachedisk.Start, error) {
	return nil, nil
}
func (b *cacheBackend) DropCache(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, "drop "+id)
}
func (b *cacheBackend) Delete(ctx context.Context, id string) error {
	b.mu.Lock()
	b.events = append(b.events, "delete "+id)
	b.mu.Unlock()
	return b.fakeBackend.Delete(ctx, id)
}

// A job that didn't succeed has its VM's cache disk layer thrown away
// before the VM goes, and is done all the same; one that succeeded keeps
// its layer.
func TestAFailedJobDropsItsCacheLayer(t *testing.T) {
	for _, tc := range []struct {
		result string // "" for no result line
		drop   bool
	}{
		{"Succeeded", false},
		{"SucceededWithIssues", false},
		{"Failed", true},
		{"Canceled", true},
		{"", true},
	} {
		t.Run(tc.result, func(t *testing.T) {
			gh := &fakeGitHub{t: t, jit: map[string][]string{}, jobsJSON: `{"jobs":[
			  {"id":1,"name":"build","status":"queued","labels":["fleetci"]}
			]}`}
			srv := httptest.NewServer(gh)
			defer srv.Close()
			tokenFile := filepath.Join(t.TempDir(), "token")
			_ = os.WriteFile(tokenFile, []byte("test-token"), 0o600)
			start := func(_ context.Context, vm VM, _ string, _ func(string)) error {
				if tc.result != "" && vm.Result != nil {
					vm.Result(tc.result)
				}
				return nil
			}
			backend := &cacheBackend{fakeBackend: fakeBackend{defaultClass: "2vcpu-1gb"}}
			d, err := New(t.Context(), Config{Repos: []string{"o/r"}, TokenFile: tokenFile, PollInterval: fleet.Duration(time.Hour), APIURL: srv.URL},
				backend, start, hclog.NewNullLogger())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			waitFor(t, func() bool { backend.mu.Lock(); defer backend.mu.Unlock(); return len(backend.deleted) == 1 })
			d.mu.Lock()
			tries := -1
			if a, ok := d.taken[1]; ok {
				tries = a.tries
			}
			d.mu.Unlock()
			cancel()
			<-done

			backend.mu.Lock()
			got := strings.Join(backend.events, ", ")
			backend.mu.Unlock()
			want := "delete fleetci-2vcpu-1gb-1"
			if tc.drop {
				want = "drop fleetci-2vcpu-1gb-1, " + want
			}
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			// done, not retried: the try doesn't count.
			if tries != 0 {
				t.Fatalf("tries %d after the job ended; want 0, done", tries)
			}
		})
	}
}
