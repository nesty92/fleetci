package citimes

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// did is a job queued at a second, started after wait, that did the parts.
func did(name string, at, wait int, parts ...Part) Job {
	j := Job{Name: name, Queued: t0.Add(time.Duration(at) * time.Second), Parts: parts}
	j.Started = j.Queued.Add(time.Duration(wait) * time.Second)
	j.Ended = j.Started
	for _, p := range parts {
		j.Ended = j.Ended.Add(p.Took)
	}
	return j
}

func part(name string, k Kind, secs int) Part {
	return Part{name, k, time.Duration(secs) * time.Second}
}

func TestOf(t *testing.T) {
	var runs []Run
	for i := range 10 {
		at := i * 1000
		build := part("build", Work, 80)
		if i > 7 {
			build = part("build", Work, 300)
		}
		runs = append(runs, Run{Workflow: "ci", Whole: true, Jobs: []Job{
			did("lint", at, 40, part("checkout", Setup, 20), part("lint", Work, 5), part("save", After, 5)),
			did("types", at, 0, part("checkout", Setup, 20), part("types", Work, 20)),
			did("test", at+10, 0, part("checkout", Setup, 20), build),
		}})
	}
	// A run that failed counts for its jobs, not for how long a run takes.
	runs = append(runs, Run{Workflow: "ci", Jobs: []Job{did("types", 20000, 0, part("checkout", Setup, 20), part("types", Work, 20))}}, Run{Workflow: "none"})
	r := Of(runs)
	w := r.Workflows
	if len(w) != 1 || w[0].Runs != 10 || w[0].Last != "test" || w[0].Took != (Spread{110 * time.Second, 330 * time.Second}) {
		t.Errorf("workflows: %+v", w)
	}
	if len(r.Jobs) != 3 || r.Jobs[0].Name != "test" || r.Jobs[1].Name != "types" || r.Jobs[1].Runs != 11 {
		t.Fatalf("jobs: %+v", r.Jobs)
	}
	if l := r.Jobs[2]; l.Wait.Half != 40*time.Second || math.Abs(l.Setup-25.0/30) > 1e-9 {
		t.Errorf("lint: %+v", l)
	}
	if p := r.Parts[0]; p.Name != "build" || math.Abs(p.Share-1240/r.Total.Seconds()) > 1e-9 {
		t.Errorf("parts: %+v", r.Parts)
	}
	look := strings.Join(r.Look, "\n")
	for _, want := range []string{"lint waits for a machine: 40s", "2 jobs of ci spend half their time or more on setup and cleaning up (types, lint)", `"build" in test varies: half its runs take 1m20s or less, the slow ones 5m0s or more`} {
		if !strings.Contains(look, want) {
			t.Errorf("no %q in:\n%s", want, look)
		}
	}
	if len(r.Look) != 3 {
		t.Errorf("says too much:\n%s", look)
	}
}

// Only some logs are read: a step's share is still of all the job's runs.
func TestShareOfUnreadLogs(t *testing.T) {
	bare := did("a", 0, 0, part("x", Work, 60))
	bare.Parts = nil
	r := Of([]Run{{Jobs: []Job{did("a", 0, 0, part("x", Work, 60)), bare, bare, did("b", 0, 0, part("y", Work, 60))}}})
	if r.Parts[0].Name != "x" || r.Parts[0].Share != 0.75 {
		t.Errorf("%+v", r.Parts)
	}
	if r := Of(nil); len(r.Jobs) != 0 {
		t.Errorf("%+v", r)
	}
}

func TestSpread(t *testing.T) {
	for n, want := range map[int]Spread{1: {1, 1}, 2: {1, 2}, 5: {3, 5}, 10: {5, 9}, 20: {10, 18}} {
		var d []time.Duration
		for i := n; i > 0; i-- {
			d = append(d, time.Duration(i))
		}
		if got := spread(d); got != want {
			t.Errorf("%d: %v, want %v", n, got, want)
		}
	}
}

func TestGitHub(t *testing.T) {
	at := func(s int) string { return t0.Add(time.Duration(s) * time.Second).Format(time.RFC3339) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t" {
			http.Error(w, "who?", http.StatusUnauthorized)
			return
		}
		type m = map[string]any
		switch r.URL.Path {
		case "/repos/o/r/actions/runs":
			_ = json.NewEncoder(w).Encode(m{"workflow_runs": []m{{"id": 1, "name": "CI"}, {"id": 2, "name": "CI"}, {"id": 3, "name": "old"}}})
		case "/repos/o/r/actions/runs/1/jobs":
			_ = json.NewEncoder(w).Encode(m{"jobs": []m{
				{"name": "test", "conclusion": "success", "created_at": at(0), "started_at": at(5), "completed_at": at(65), "steps": []m{
					{"name": "Set up job", "started_at": at(5), "completed_at": at(7)},
					{"name": "Run a/b@0123456789012345678901234567890123456789", "started_at": at(7), "completed_at": at(60)},
					{"name": "skipped", "started_at": nil, "completed_at": nil},
				}},
				{"name": "deploy", "conclusion": "skipped", "created_at": at(0)},
			}})
		case "/repos/o/r/actions/runs/2/jobs":
			_ = json.NewEncoder(w).Encode(m{"jobs": []m{{"name": "test", "conclusion": "failure", "created_at": at(0)}}})
		default:
			t.Errorf("asked %s", r.URL)
		}
	}))
	defer srv.Close()
	runs, err := GitHub(t.Context(), Source{srv.URL, "t", srv.Client()}, "o/r", 2)
	if err != nil || len(runs) != 2 {
		t.Fatalf("%+v, %v", runs, err)
	}
	if !runs[0].Whole || len(runs[0].Jobs) != 1 || runs[1].Whole || len(runs[1].Jobs) != 0 {
		t.Errorf("%+v", runs)
	}
	j := runs[0].Jobs[0]
	if j.Started.Sub(j.Queued) != 5*time.Second || len(j.Parts) != 2 || j.Parts[0] != part("Set up job", Setup, 2) || j.Parts[1] != part("Run a/b@0123456", Work, 53) {
		t.Errorf("%+v", j)
	}
	if _, err := GitHub(t.Context(), Source{srv.URL, "no", srv.Client()}, "o/r", 2); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a refusal gave %v", err)
	}
}

func TestGitHubKind(t *testing.T) {
	for step, want := range map[string]Kind{
		"Set up job": Setup, "Set up runner": Setup, "Set up the database": Work, "Initialize containers": Setup,
		"Run actions/checkout@v5": Setup, "Run astral-sh/setup-uv@v6": Setup, "Run actions/cache/restore@v4": Setup, "Run actions/cache/save@v4": After,
		"Run docker/build-push-action@v6": Work, "Run actions/upload-artifact@v7": After, "Run make setup": Work, "Run go test ./...": Work,
		"Post Run actions/checkout@v5": After, "Complete job": After, "Complete the release": Work, "Build": Work,
	} {
		if got := githubKind(step); got != want {
			t.Errorf("%q is %d, want %d", step, got, want)
		}
	}
}

func TestGitLab(t *testing.T) {
	log := "section_start:100:prepare_executor\r\x1b[0K\nPulling\nsection_end:120:prepare_executor\r\x1b[0Ksection_start:120:step_script\r\x1b[0K\n" +
		strings.Repeat("a line longer than the buffer ", 5000) + "\nsection_start:130:my_section\r\x1b[0K\nsection_end:140:my_section\r\x1b[0K\n" +
		"section_end:180:step_script\r\x1b[0Ksection_start:180:archive_cache\r\x1b[0K\nsection_end:185:archive_cache\r\x1b[0K\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.EscapedPath(), "/projects/g%2Fp")
		switch path {
		case "/pipelines":
			fmt.Fprint(w, `[{"id":1,"status":"success"},{"id":2,"status":"failed"}]`)
		case "/pipelines/1/jobs":
			fmt.Fprint(w, `[{"id":10,"name":"a","started_at":"2026-01-01T00:01:00Z","finished_at":"2026-01-01T00:02:00Z","queued_duration":7.5},{"id":11,"name":"trigger"}]`)
		case "/pipelines/2/jobs":
			fmt.Fprint(w, `[{"id":20,"name":"a","started_at":"2026-01-01T00:01:00Z","finished_at":"2026-01-01T00:02:00Z","queued_duration":null}]`)
		case "/jobs/10/trace":
			fmt.Fprint(w, log)
		case "/jobs/20/trace":
			http.NotFound(w, r)
		default:
			t.Errorf("asked %s", r.URL)
		}
	}))
	defer srv.Close()
	runs, err := GitLab(t.Context(), Source{srv.URL, "", srv.Client()}, "g/p", 50)
	if err != nil || len(runs) != 2 || !runs[0].Whole || runs[1].Whole || len(runs[0].Jobs) != 1 || len(runs[1].Jobs) != 1 {
		t.Fatalf("%+v, %v", runs, err)
	}
	j := runs[0].Jobs[0]
	want := []Part{part("start the environment", Setup, 20), part("script", Work, 60), part("save the cache", After, 5)}
	if j.Started.Sub(j.Queued) != 7500*time.Millisecond || fmt.Sprint(j.Parts) != fmt.Sprint(want) {
		t.Errorf("%+v", j)
	}
}
