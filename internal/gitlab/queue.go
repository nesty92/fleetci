package gitlab

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nesty92/fleetci/internal/mergequeue"
)

// QueueForge is a project as the merge queue sees it. A merge request asks
// to be merged by a label, from someone who may merge it.
type QueueForge struct {
	web, project, label, token string
	http                       *http.Client

	mu  sync.Mutex
	may map[string]string // who labelled what → why they may not merge
}

// NewQueueForge signs in with the token in the file, which is the queue's
// own: a project's, with the api and write_repository scopes, and a role that
// may push to the branch.
func NewQueueForge(web, project, label, tokenFile string) (*QueueForge, error) {
	web = strings.TrimRight(cmp.Or(web, "https://gitlab.com"), "/")
	if u, err := url.Parse(web); err != nil || u.Host == "" {
		return nil, fmt.Errorf("gitlab: url %q: want https://host", web)
	}
	if !strings.Contains(project, "/") || strings.ContainsAny(project, " \t\"\\?#%") {
		return nil, fmt.Errorf("gitlab: project %q: want group/name", project)
	}
	if tokenFile == "" {
		return nil, errors.New("gitlab: token_file is required")
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("gitlab: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return nil, fmt.Errorf("gitlab: %s is empty", tokenFile)
	}
	return &QueueForge{web: web, project: project, label: label, token: tok, http: &http.Client{Timeout: 30 * time.Second}, may: map[string]string{}}, nil
}

func (f *QueueForge) Name() string {
	return strings.TrimPrefix(f.web, "https://") + "/" + f.project
}

type queueAPIError struct {
	what   string
	status int
}

func (e queueAPIError) Error() string { return e.what }

func (f *QueueForge) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, f.web+"/api/v4/projects/"+url.PathEscape(f.project)+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+f.token) // an access token or an OAuth one
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return queueAPIError{fmt.Sprintf("gitlab: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(raw))), resp.StatusCode}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func isStatus(err error, status int) bool {
	var e queueAPIError
	return errors.As(err, &e) && e.status == status
}

func (f *QueueForge) DefaultBranch(ctx context.Context) (string, error) {
	var p struct {
		DefaultBranch string `json:"default_branch"`
	}
	err := f.do(ctx, http.MethodGet, "", nil, &p)
	return p.DefaultBranch, err
}

func (f *QueueForge) Ref(n int) string { return fmt.Sprintf("refs/merge-requests/%d/head", n) }

func (f *QueueForge) Remote(context.Context) (string, string, error) {
	return f.web + "/" + f.project + ".git", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+f.token)), nil
}

type askedMerge struct {
	IID      int    `json:"iid"`
	SHA      string `json:"sha"`
	Title    string `json:"title"`
	URL      string `json:"web_url"`
	Draft    bool   `json:"draft"`
	Source   int    `json:"source_project_id"`
	Target   int    `json:"target_project_id"`
	Status   string `json:"detailed_merge_status"`
	Pipeline *struct {
		SHA    string `json:"sha"`
		Status string `json:"status"`
	} `json:"head_pipeline"`
}

type labelEvent struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"created_at"`
	Action string    `json:"action"`
	User   struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	} `json:"user"`
	Label *struct {
		Name string `json:"name"`
	} `json:"label"`
}

// Asked lists the merge requests with the label. Whether one may be merged is
// GitLab's word: its approvals, its threads, its own pipeline.
func (f *QueueForge) Asked(ctx context.Context, branch string) ([]mergequeue.Change, error) {
	type asked struct {
		mergequeue.Change
		at time.Time
	}
	var all []asked
	for page := 1; ; page++ {
		var list []askedMerge
		q := url.Values{"state": {"opened"}, "labels": {f.label}, "target_branch": {branch}, "per_page": {"100"}, "page": {fmt.Sprint(page)}, "order_by": {"created_at"}, "sort": {"asc"}}
		if err := f.do(ctx, http.MethodGet, "/merge_requests?"+q.Encode(), nil, &list); err != nil {
			return nil, err
		}
		for _, l := range list {
			// The list leaves the pipeline out.
			var m askedMerge
			if err := f.do(ctx, http.MethodGet, fmt.Sprintf("/merge_requests/%d", l.IID), nil, &m); err != nil {
				return nil, err
			}
			e, err := f.labelled(ctx, m.IID)
			if err != nil {
				return nil, err
			}
			c := asked{mergequeue.Change{Number: m.IID, Head: m.SHA, Title: m.Title, URL: m.URL, By: e.User.Username}, e.At}
			c.Refuse, c.Wait = mergeVerdict(m)
			if c.Refuse == "" {
				if c.Refuse, err = f.mayMerge(ctx, branch, e); err != nil {
					return nil, err
				}
			}
			all = append(all, c)
		}
		if len(list) < 100 {
			break
		}
	}
	slices.SortStableFunc(all, func(a, b asked) int { return a.at.Compare(b.at) })
	out := make([]mergequeue.Change, len(all))
	for i, c := range all {
		out[i] = c.Change
	}
	return out, nil
}

// labelled is when the label was last set on a merge request, and by whom.
func (f *QueueForge) labelled(ctx context.Context, iid int) (labelEvent, error) {
	var last labelEvent
	for page := 1; ; page++ {
		var events []labelEvent
		if err := f.do(ctx, http.MethodGet, fmt.Sprintf("/merge_requests/%d/resource_label_events?per_page=100&page=%d", iid, page), nil, &events); err != nil {
			return last, err
		}
		for _, e := range events {
			if e.Action == "add" && e.Label != nil && e.Label.Name == f.label && e.ID > last.ID {
				last = e
			}
		}
		if len(events) < 100 {
			return last, nil
		}
	}
}

// mergeVerdict is what GitLab says of a merge request: why it can't be
// merged, or that it isn't known yet.
// https://docs.gitlab.com/api/merge_requests/#merge-status
func mergeVerdict(m askedMerge) (refuse string, wait bool) {
	pipeline := ""
	if m.Pipeline != nil && m.Pipeline.SHA == m.SHA {
		pipeline = m.Pipeline.Status
	}
	switch {
	case m.Source != m.Target:
		// Its code would run as the project's own, with its secrets, on the
		// project's machines; and its author could still change it.
		return "it comes from a fork. The merge queue only takes branches of this project.", false
	case m.Draft:
		return "it is a draft.", false
	case pipeline == "failed" || pipeline == "canceled":
		return "its own pipeline " + pipeline + ".", false
	case slices.Contains([]string{"created", "waiting_for_resource", "preparing", "pending", "running", "canceling"}, pipeline):
		return "", true
	}
	switch m.Status {
	case "mergeable", "need_rebase":
		return "", false
	case "checking", "unchecked", "preparing", "ci_still_running", "approvals_syncing":
		return "", true
	}
	return "GitLab says it can't be merged: " + strings.ReplaceAll(m.Status, "_", " ") + ".", false
}

const developer = 30 // GitLab's access level

// mayMerge says why whoever set the label may not merge into the branch.
func (f *QueueForge) mayMerge(ctx context.Context, branch string, e labelEvent) (string, error) {
	if e.User.ID == 0 {
		return "it isn't known who set the label.", nil
	}
	key := fmt.Sprint(e.ID)
	f.mu.Lock()
	why, ok := f.may[key]
	f.mu.Unlock()
	if ok {
		return why, nil
	}
	var member struct {
		Level int `json:"access_level"`
	}
	if err := f.do(ctx, http.MethodGet, fmt.Sprintf("/members/all/%d", e.User.ID), nil, &member); err != nil && !isStatus(err, http.StatusNotFound) {
		return "", err
	}
	var rule struct {
		Merge []struct {
			Level int   `json:"access_level"`
			User  int64 `json:"user_id"`
			Group int64 `json:"group_id"`
		} `json:"merge_access_levels"`
	}
	may := member.Level >= developer
	err := f.do(ctx, http.MethodGet, "/protected_branches/"+url.PathEscape(branch), nil, &rule)
	switch {
	case err == nil:
		// A rule for a group isn't followed: its members would have to be read.
		may = may && slices.ContainsFunc(rule.Merge, func(l struct {
			Level int   `json:"access_level"`
			User  int64 `json:"user_id"`
			Group int64 `json:"group_id"`
		}) bool {
			if l.User != 0 {
				return l.User == e.User.ID
			}
			return l.Group == 0 && l.Level > 0 && member.Level >= l.Level
		})
	case !isStatus(err, http.StatusNotFound):
		return "", err
	}
	if !may {
		why = e.User.Username + " may not merge into " + branch + "."
	}
	f.mu.Lock()
	f.may[key] = why
	f.mu.Unlock()
	return why, nil
}

type queuePipeline struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	URL    string `json:"web_url"`
}

func (f *QueueForge) pipelines(ctx context.Context, branch, commit string) ([]queuePipeline, error) {
	var out []queuePipeline
	q := url.Values{"sha": {commit}, "ref": {branch}, "order_by": {"id"}, "sort": {"desc"}}
	err := f.do(ctx, http.MethodGet, "/pipelines?"+q.Encode(), nil, &out)
	return out, err
}

// CI is the commit's newest pipeline: someone may have started one again.
func (f *QueueForge) CI(ctx context.Context, branch, commit string) (mergequeue.Run, error) {
	ps, err := f.pipelines(ctx, branch, commit)
	if err != nil || len(ps) == 0 {
		return mergequeue.Run{}, err
	}
	s := mergequeue.Running
	switch ps[0].Status {
	case "success":
		s = mergequeue.Passed
	case "failed", "skipped":
		s = mergequeue.Failed
	case "canceled":
		s = mergequeue.Cancelled
	}
	return mergequeue.Run{Seen: len(ps), Status: s, URL: ps[0].URL}, nil
}

func (f *QueueForge) Stop(ctx context.Context, branch, commit string) error {
	ps, err := f.pipelines(ctx, branch, commit)
	errs := []error{err}
	for _, p := range ps {
		if !slices.Contains([]string{"success", "failed", "skipped", "canceled", "canceling"}, p.Status) {
			errs = append(errs, f.do(ctx, http.MethodPost, fmt.Sprintf("/pipelines/%d/cancel", p.ID), nil, nil))
		}
	}
	return errors.Join(errs...)
}

func (f *QueueForge) Tell(ctx context.Context, n int, text string, done bool) error {
	if done {
		// First, so that a comment that fails is tried again alone.
		if err := f.do(ctx, http.MethodPut, fmt.Sprintf("/merge_requests/%d", n), map[string]string{"remove_labels": f.label}, nil); err != nil {
			return err
		}
	}
	return f.do(ctx, http.MethodPost, fmt.Sprintf("/merge_requests/%d/notes", n), map[string]string{"body": text}, nil)
}
