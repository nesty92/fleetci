package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nesty92/fleetci/internal/mergequeue"
)

// QueueForge is a repo as the merge queue sees it. A pull request asks to be
// merged by a label, from someone who may merge it.
type QueueForge struct {
	repo, owner, name string
	label             string
	web               string // https://github.com
	gh, gql           *client

	mu  sync.Mutex
	may map[string]string // who labelled what, when → why they may not
}

// NewQueueForge signs in with cfg's token or App, which are the queue's own:
// they need to write contents, pull requests and issues, and read checks,
// commit statuses, Actions (write, to cancel runs) and metadata.
func NewQueueForge(cfg Config, repo, label string) (*QueueForge, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.ContainsAny(repo, " \t\"\\?#%") || strings.Contains(name, "/") {
		return nil, fmt.Errorf("github: project %q: want owner/name", repo)
	}
	hc := &http.Client{Timeout: 30 * time.Second}
	cfg.Repos, cfg.Orgs = []string{repo}, nil
	t, err := cfg.auth(hc)
	if err != nil {
		return nil, err
	}
	api := strings.TrimRight(cfg.APIURL, "/")
	web := "https://github.com"
	if api == "" {
		api = "https://api.github.com"
	}
	if u, err := url.Parse(api); err != nil {
		return nil, err
	} else if u.Host != "api.github.com" {
		web = u.Scheme + "://" + u.Host
	}
	return &QueueForge{repo: repo, owner: owner, name: name, label: label, web: web, gh: newClient(api, t, hc),
		// GitHub Enterprise Server has it beside /api/v3.
		gql: newClient(strings.TrimSuffix(api, "/v3"), t, hc), may: map[string]string{}}, nil
}

func (f *QueueForge) Name() string { return strings.TrimPrefix(f.web, "https://") + "/" + f.repo }

func (f *QueueForge) DefaultBranch(ctx context.Context) (string, error) {
	r, err := f.gh.repo(ctx, f.repo)
	return r.DefaultBranch, err
}

func (f *QueueForge) Ref(n int) string { return fmt.Sprintf("refs/pull/%d/head", n) }

func (f *QueueForge) Remote(ctx context.Context) (string, string, error) {
	tok, _, err := f.gh.tokens.token(ctx, f.owner)
	if err != nil {
		return "", "", err
	}
	return f.web + "/" + f.repo + ".git", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok)), nil
}

const askedQuery = `query($owner: String!, $name: String!, $label: String!, $base: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(first: 50, after: $after, states: OPEN, labels: [$label], baseRefName: $base) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url isDraft isCrossRepository headRefOid reviewDecision mergeStateStatus
        commits(last: 1) { nodes { commit { oid statusCheckRollup { state } } } }
        timelineItems(last: 50, itemTypes: [LABELED_EVENT]) {
          nodes { ... on LabeledEvent { createdAt actor { login } label { name } } }
        }
      }
    }
  }
}`

type askedPull struct {
	Number            int
	Title             string
	URL               string
	IsDraft           bool
	IsCrossRepository bool
	HeadRefOid        string
	ReviewDecision    string
	MergeStateStatus  string
	Commits           struct {
		Nodes []struct {
			Commit struct {
				Oid               string
				StatusCheckRollup *struct{ State string }
			}
		}
	}
	TimelineItems struct {
		Nodes []struct {
			CreatedAt time.Time
			Actor     *struct{ Login string }
			Label     struct{ Name string }
		}
	}
}

// Asked lists the pull requests with the label. Whether one may be merged is
// GitHub's word: its reviews, its own checks, and the branch's rules.
func (f *QueueForge) Asked(ctx context.Context, branch string) ([]mergequeue.Change, error) {
	type asked struct {
		mergequeue.Change
		at time.Time
	}
	var all []asked
	after := any(nil)
	for {
		var out struct {
			Data struct {
				Repository struct {
					PullRequests struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []askedPull
					}
				}
			}
			Errors []struct{ Message string }
		}
		body := map[string]any{"query": askedQuery, "variables": map[string]any{"owner": f.owner, "name": f.name, "label": f.label, "base": branch, "after": after}}
		if err := f.gql.doAs(ctx, f.owner, http.MethodPost, "/graphql", body, &out); err != nil {
			return nil, err
		}
		if len(out.Errors) > 0 {
			// Half a list would take the others out of the queue.
			return nil, fmt.Errorf("github: listing the pull requests to merge: %s", out.Errors[0].Message)
		}
		prs := out.Data.Repository.PullRequests
		for _, p := range prs.Nodes {
			c := asked{Change: mergequeue.Change{Number: p.Number, Head: p.HeadRefOid, Title: p.Title, URL: p.URL}}
			for _, l := range p.TimelineItems.Nodes {
				if strings.EqualFold(l.Label.Name, f.label) && !l.CreatedAt.Before(c.at) {
					c.at, c.By = l.CreatedAt, ""
					if l.Actor != nil {
						c.By = l.Actor.Login
					}
				}
			}
			c.Refuse, c.Wait = verdict(p)
			if c.Refuse == "" {
				var err error
				if c.Refuse, err = f.mayMerge(ctx, c.By, fmt.Sprintf("%d %d", c.Number, c.at.Unix())); err != nil {
					return nil, err
				}
			}
			all = append(all, c)
		}
		if !prs.PageInfo.HasNextPage {
			break
		}
		after = prs.PageInfo.EndCursor
	}
	slices.SortStableFunc(all, func(a, b asked) int { return a.at.Compare(b.at) })
	out := make([]mergequeue.Change, len(all))
	for i, c := range all {
		out[i] = c.Change
	}
	return out, nil
}

// verdict is what GitHub says of a pull request: why it can't be merged, or
// that it isn't known yet.
func verdict(p askedPull) (refuse string, wait bool) {
	checks := ""
	for _, n := range p.Commits.Nodes {
		if n.Commit.Oid != p.HeadRefOid {
			return "", true // commits just came
		}
		if n.Commit.StatusCheckRollup != nil {
			checks = n.Commit.StatusCheckRollup.State
		}
	}
	switch {
	case p.IsCrossRepository:
		// Its code would run as the repo's own, with its secrets, on the
		// repo's machines; and its author could still change it.
		return "it comes from a fork. The merge queue only takes branches of this repository.", false
	case p.IsDraft:
		return "it is a draft.", false
	case p.ReviewDecision == "CHANGES_REQUESTED":
		return "a review asks for changes.", false
	case p.ReviewDecision == "REVIEW_REQUIRED":
		return "it still needs an approving review.", false
	case checks == "FAILURE" || checks == "ERROR":
		return "its own checks failed.", false
	case checks == "PENDING" || checks == "EXPECTED":
		return "", true
	case p.MergeStateStatus == "BLOCKED":
		return "the branch's rules don't allow merging it.", false
	}
	return "", false
}

// mayMerge says why whoever set the label may not merge: triage may label,
// and not merge.
func (f *QueueForge) mayMerge(ctx context.Context, user, event string) (string, error) {
	key := user + " " + event
	f.mu.Lock()
	why, ok := f.may[key]
	f.mu.Unlock()
	if ok {
		return why, nil
	}
	if user == "" {
		return "it isn't known who set the label.", nil
	}
	var p struct {
		Permission string `json:"permission"`
	}
	err := f.gh.do(ctx, http.MethodGet, "/repos/"+f.repo+"/collaborators/"+url.PathEscape(user)+"/permission", nil, &p)
	if err != nil && !errors.Is(err, errNotFound) {
		return "", err
	}
	if p.Permission != "admin" && p.Permission != "write" {
		why = user + " may not merge in this repository."
	}
	f.mu.Lock()
	f.may[key] = why
	f.mu.Unlock()
	return why, nil
}

type queueRun struct {
	ID         int64  `json:"id"`
	HeadBranch string `json:"head_branch"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
}

func (f *QueueForge) runsOf(ctx context.Context, branch, commit string) ([]queueRun, error) {
	var out struct {
		Runs []queueRun `json:"workflow_runs"`
	}
	q := url.Values{"head_sha": {commit}, "per_page": {"100"}}
	err := f.gh.do(ctx, http.MethodGet, "/repos/"+f.repo+"/actions/runs?"+q.Encode(), nil, &out)
	return slices.DeleteFunc(out.Runs, func(r queueRun) bool { return r.HeadBranch != branch }), err
}

// CI is every workflow's run together: one that failed fails it, and it
// passed when all did, and not all were skipped.
func (f *QueueForge) CI(ctx context.Context, branch, commit string) (mergequeue.Run, error) {
	runs, err := f.runsOf(ctx, branch, commit)
	if err != nil || len(runs) == 0 {
		return mergequeue.Run{}, err
	}
	out := mergequeue.Run{Seen: len(runs), Status: mergequeue.Failed, URL: runs[0].URL}
	count := map[mergequeue.Status]int{}
	for _, r := range runs {
		s := mergequeue.Running
		if r.Status == "completed" {
			switch r.Conclusion {
			case "success":
				s = mergequeue.Passed
			case "skipped", "neutral":
				continue
			case "cancelled":
				s = mergequeue.Cancelled
			default:
				s = mergequeue.Failed
			}
		}
		if count[s]++; count[s] == 1 && s != mergequeue.Passed {
			out.URL = r.URL
		}
	}
	for _, s := range []mergequeue.Status{mergequeue.Passed, mergequeue.Running, mergequeue.Cancelled, mergequeue.Failed} {
		if count[s] > 0 {
			out.Status = s // the last that holds says it
		}
	}
	return out, nil
}

func (f *QueueForge) Stop(ctx context.Context, branch, commit string) error {
	runs, err := f.runsOf(ctx, branch, commit)
	errs := []error{err}
	for _, r := range runs {
		if r.Status == "completed" {
			continue
		}
		err := f.gh.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/actions/runs/%d/cancel", f.repo, r.ID), nil, nil)
		if !conflict(err) { // it ended meanwhile
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (f *QueueForge) Tell(ctx context.Context, n int, text string, done bool) error {
	if done {
		// First, so that a comment that fails is tried again alone.
		err := f.gh.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/issues/%d/labels/%s", f.repo, n, url.PathEscape(f.label)), nil, nil)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
	}
	return f.gh.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", f.repo, n), map[string]string{"body": text}, nil)
}
