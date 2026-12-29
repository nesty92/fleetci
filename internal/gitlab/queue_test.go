package gitlab

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesty92/fleetci/internal/mergequeue"
)

func queueForge(t *testing.T, h http.HandlerFunc) *QueueForge {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := NewQueueForge(srv.URL, "g/p", "merge-queue", tok)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestQueueAsked(t *testing.T) {
	type m = map[string]any
	mr := func(set m) m {
		out := m{"sha": "h", "source_project_id": 1, "target_project_id": 1, "detailed_merge_status": "mergeable", "head_pipeline": m{"sha": "h", "status": "success"}}
		for k, v := range set {
			out[k] = v
		}
		return out
	}
	const maintainer, dev = 1, 2
	cases := []struct {
		mr   m
		by   int
		want string
	}{
		{mr(nil), maintainer, ""},
		{mr(nil), dev, "may not merge into main"}, // main is the maintainers'
		{mr(nil), 3, "may not merge into main"},   // no member
		{mr(m{"source_project_id": 2}), maintainer, "from a fork"},
		{mr(m{"draft": true}), maintainer, "draft"},
		{mr(m{"head_pipeline": m{"sha": "h", "status": "running"}}), maintainer, "wait"},
		{mr(m{"head_pipeline": m{"sha": "h", "status": "failed"}}), maintainer, "pipeline failed"},
		{mr(m{"head_pipeline": m{"sha": "old", "status": "failed"}}), maintainer, ""},
		{mr(m{"head_pipeline": nil}), maintainer, ""},
		{mr(m{"detailed_merge_status": "checking"}), maintainer, "wait"},
		{mr(m{"detailed_merge_status": "not_approved"}), maintainer, "not approved"},
		{mr(m{"detailed_merge_status": "something_new"}), maintainer, "something new"},
	}
	f := queueForge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t" {
			http.Error(w, "who?", http.StatusUnauthorized)
			return
		}
		path, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v4/projects/g%2Fp")
		if !ok {
			t.Errorf("asked %s", r.URL)
		}
		var n int
		var out any
		switch {
		case path == "/merge_requests":
			var list []m
			for i := range cases {
				list = append(list, m{"iid": i + 1})
			}
			out = list
		case strings.HasSuffix(path, "/resource_label_events"):
			fmt.Sscanf(path, "/merge_requests/%d/", &n)
			label := m{"name": "merge-queue"}
			out = []m{
				{"id": 10*n + 1, "action": "add", "created_at": "2026-01-01T00:00:00Z", "user": m{"id": 9, "username": "u9"}, "label": label},
				{"id": 10*n + 2, "action": "remove", "created_at": "2026-01-02T00:00:00Z", "user": m{"id": 9, "username": "u9"}, "label": label},
				{"id": 10*n + 3, "action": "add", "created_at": fmt.Sprintf("2026-01-03T00:00:%02dZ", 30-n), "user": m{"id": cases[n-1].by, "username": "u"}, "label": label},
				{"id": 10*n + 4, "action": "add", "created_at": "2026-01-04T00:00:00Z", "user": m{"id": 9, "username": "u9"}, "label": m{"name": "bug"}},
				{"id": 10*n + 5, "action": "add", "created_at": "2026-01-04T00:00:00Z", "user": m{"id": 9}, "label": nil},
			}
		case path == "/members/all/1":
			out = m{"access_level": 40}
		case path == "/members/all/2":
			out = m{"access_level": 30}
		case path == "/protected_branches/main":
			out = m{"merge_access_levels": []m{{"access_level": 40}}}
		default:
			if _, err := fmt.Sscanf(path, "/merge_requests/%d", &n); err != nil {
				http.NotFound(w, r)
				return
			}
			c := cases[n-1].mr
			c["iid"] = n
			out = c
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	got, err := f.Asked(t.Context(), "main")
	if err != nil || len(got) != len(cases) {
		t.Fatalf("%v, %v", got, err)
	}
	if got[0].Number != len(cases) {
		t.Errorf("first is !%d, want the one labelled first", got[0].Number)
	}
	for _, c := range got {
		want, is := cases[c.Number-1].want, c.Refuse
		if c.Wait {
			is = "wait"
		}
		if want == "" && is != "" || !strings.Contains(is, want) {
			t.Errorf("!%d: %q, want %q", c.Number, is, want)
		}
	}
}

func TestQueueCI(t *testing.T) {
	status, cancelled := "", 0
	f := queueForge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			cancelled++
			return
		}
		if r.URL.Query().Get("sha") != "c" || r.URL.Query().Get("ref") != "b" {
			t.Errorf("asked %s", r.URL)
		}
		if status == "" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprintf(w, `[{"id":7,"status":%q}]`, status)
	})
	for s, want := range map[string]mergequeue.Status{"": "", "success": mergequeue.Passed, "failed": mergequeue.Failed, "skipped": mergequeue.Failed,
		"canceled": mergequeue.Cancelled, "canceling": mergequeue.Running, "pending": mergequeue.Running, "manual": mergequeue.Running} {
		status = s
		if got, err := f.CI(t.Context(), "b", "c"); err != nil || got.Status != want {
			t.Errorf("%q: %+v, %v", s, got, err)
		}
	}
	for _, status = range []string{"running", "success"} {
		if err := f.Stop(t.Context(), "b", "c"); err != nil {
			t.Fatal(err)
		}
	}
	if cancelled != 1 {
		t.Errorf("cancelled %d", cancelled)
	}
}
