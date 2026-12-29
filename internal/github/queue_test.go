package github

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	f, err := NewQueueForge(Config{TokenFile: tok, APIURL: srv.URL}, "o/r", "merge-queue")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func pull(n int, by, at string, set map[string]any) map[string]any {
	p := map[string]any{"number": n, "title": fmt.Sprint("pr ", n), "headRefOid": "h", "mergeStateStatus": "CLEAN",
		"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": "h", "statusCheckRollup": map[string]any{"state": "SUCCESS"}}}}},
		"timelineItems": map[string]any{"nodes": []any{map[string]any{"createdAt": at, "actor": map[string]any{"login": by}, "label": map[string]any{"name": "merge-queue"}}}}}
	for k, v := range set {
		p[k] = v
	}
	return p
}

func checks(oid, state string) map[string]any {
	return map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": oid, "statusCheckRollup": map[string]any{"state": state}}}}}
}

func TestQueueAsked(t *testing.T) {
	const early, late = "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
	pages := [][]any{{
		pull(1, "writer", late, nil),
		pull(2, "writer", early, nil),
		pull(3, "triager", late, nil),
		pull(4, "writer", late, map[string]any{"isCrossRepository": true}),
		pull(5, "writer", late, map[string]any{"isDraft": true}),
		pull(6, "writer", late, map[string]any{"reviewDecision": "REVIEW_REQUIRED"}),
	}, {
		pull(7, "writer", late, map[string]any{"commits": checks("h", "PENDING")}),
		pull(8, "writer", late, map[string]any{"commits": checks("h", "FAILURE")}),
		pull(9, "writer", late, map[string]any{"commits": checks("older", "SUCCESS")}),
		pull(10, "writer", late, map[string]any{"mergeStateStatus": "BLOCKED"}),
		pull(11, "stranger", late, nil),
	}}
	broken := false
	f := queueForge(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			var in struct {
				Variables map[string]any
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			page := 0
			if in.Variables["after"] == "next" {
				page = 1
			}
			out := map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequests": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": page == 0, "endCursor": "next"}, "nodes": pages[page]}}}}
			if broken {
				out["errors"] = []any{map[string]any{"message": "timeout"}}
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/repos/o/r/collaborators/writer/permission":
			fmt.Fprint(w, `{"permission":"write"}`)
		case "/repos/o/r/collaborators/triager/permission":
			fmt.Fprint(w, `{"permission":"read","role_name":"triage"}`)
		default:
			http.NotFound(w, r)
		}
	})
	got, err := f.Asked(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Number != 2 {
		t.Errorf("first is #%d, want #2, labelled first", got[0].Number)
	}
	want := map[int]string{1: "", 2: "", 3: "triager may not merge", 4: "from a fork", 5: "draft", 6: "approving review", 7: "wait", 8: "own checks failed", 9: "wait", 10: "rules", 11: "stranger may not merge"}
	for _, c := range got {
		w, is := want[c.Number], c.Refuse
		if c.Wait {
			is = "wait"
		}
		if w == "" && is != "" || !strings.Contains(is, w) {
			t.Errorf("#%d: %q, want %q", c.Number, is, w)
		}
		delete(want, c.Number)
	}
	if len(want) > 0 {
		t.Errorf("not listed: %v", want)
	}
	broken = true
	if _, err := f.Asked(t.Context(), "main"); err == nil {
		t.Error("half a list was taken for the whole")
	}
}

func TestQueueCI(t *testing.T) {
	var runs []map[string]any
	var cancelled []string
	f := queueForge(t, func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutSuffix(r.URL.Path, "/cancel"); ok {
			cancelled = append(cancelled, id[strings.LastIndex(id, "/")+1:])
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
	})
	for _, tc := range []struct {
		runs string // status or conclusion of each
		want mergequeue.Status
		seen int
	}{
		{"", "", 0},
		{"success success", mergequeue.Passed, 2},
		{"success skipped", mergequeue.Passed, 2},
		{"skipped skipped", mergequeue.Failed, 2}, // it tested nothing
		{"success in_progress", mergequeue.Running, 2},
		{"in_progress failure", mergequeue.Failed, 2},
		{"success timed_out", mergequeue.Failed, 2},
		{"success startup_failure", mergequeue.Failed, 2},
		{"success cancelled", mergequeue.Cancelled, 2},
	} {
		runs = []map[string]any{{"id": 99, "head_branch": "elsewhere", "status": "completed", "conclusion": "failure"}}
		for i, s := range strings.Fields(tc.runs) {
			r := map[string]any{"id": i, "head_branch": "b", "status": "completed", "conclusion": s}
			if s == "in_progress" {
				r["status"], r["conclusion"] = s, nil
			}
			runs = append(runs, r)
		}
		got, err := f.CI(t.Context(), "b", "c")
		if err != nil || got.Status != tc.want || got.Seen != tc.seen {
			t.Errorf("%q: %+v, %v; want %q", tc.runs, got, err, tc.want)
		}
	}
	runs = []map[string]any{{"id": 1, "head_branch": "b", "status": "completed"}, {"id": 2, "head_branch": "b", "status": "queued"}, {"id": 3, "head_branch": "main", "status": "queued"}}
	if err := f.Stop(t.Context(), "b", "c"); err != nil || !slices.Equal(cancelled, []string{"2"}) {
		t.Errorf("cancelled %v, %v", cancelled, err)
	}
}

func TestQueueTell(t *testing.T) {
	var did []string
	f := queueForge(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		did = append(did, r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(b)))
		if r.Method == http.MethodDelete {
			http.NotFound(w, r) // someone took it off already
		}
	})
	if err := f.Tell(t.Context(), 4, "hi", true); err != nil {
		t.Fatal(err)
	}
	want := []string{"DELETE /repos/o/r/issues/4/labels/merge-queue ", `POST /repos/o/r/issues/4/comments {"body":"hi"}`}
	if !slices.Equal(did, want) {
		t.Errorf("did %q", did)
	}
}
