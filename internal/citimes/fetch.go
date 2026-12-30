package citimes

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source is where a project's runs are read from.
type Source struct {
	API   string // such as https://api.github.com, https://gitlab.com/api/v4
	Token string // empty for a public project
	HTTP  *http.Client
}

func (s Source) open(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.API, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, statusError{fmt.Sprintf("GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b))), resp.StatusCode}
	}
	return resp.Body, nil
}

type statusError struct {
	msg    string
	status int
}

func (e statusError) Error() string { return e.msg }

func (s Source) get(ctx context.Context, path string, out any) error {
	b, err := s.open(ctx, path)
	if err != nil {
		return err
	}
	defer b.Close()
	return json.NewDecoder(b).Decode(out)
}

// each calls f for 0 to n-1, eight at a time, and stops at an error.
func each(ctx context.Context, n int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan int)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range next {
				if err := f(ctx, i); err != nil {
					cancel(err)
				}
			}
		})
	}
	for i := range n {
		select {
		case next <- i:
		case <-ctx.Done():
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

// GitHub reads a repo's last n finished runs.
func GitHub(ctx context.Context, s Source, repo string, n int) ([]Run, error) {
	type run struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	var list []run
	for page := 1; len(list) < n; page++ {
		var out struct {
			Runs []run `json:"workflow_runs"`
		}
		if err := s.get(ctx, fmt.Sprintf("/repos/%s/actions/runs?status=completed&per_page=%d&page=%d", repo, min(n, 100), page), &out); err != nil {
			return nil, err
		}
		list = append(list, out.Runs...)
		if len(out.Runs) < min(n, 100) {
			break
		}
	}
	list = list[:min(n, len(list))]
	runs := make([]Run, len(list))
	err := each(ctx, len(list), func(ctx context.Context, i int) error {
		runs[i] = Run{Workflow: list[i].Name, Whole: true}
		for page := 1; ; page++ {
			var out struct {
				Jobs []struct {
					Name       string    `json:"name"`
					Conclusion string    `json:"conclusion"`
					Created    time.Time `json:"created_at"`
					Started    time.Time `json:"started_at"`
					Completed  time.Time `json:"completed_at"`
					Steps      []struct {
						Name      string     `json:"name"`
						Started   *time.Time `json:"started_at"`
						Completed *time.Time `json:"completed_at"`
					} `json:"steps"`
				} `json:"jobs"`
			}
			if err := s.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100&page=%d", repo, list[i].ID, page), &out); err != nil {
				return err
			}
			for _, j := range out.Jobs {
				if j.Conclusion == "skipped" {
					continue
				}
				if j.Conclusion != "success" {
					runs[i].Whole = false
					continue
				}
				job := Job{Name: j.Name, Queued: j.Created, Started: j.Started, Ended: j.Completed}
				for _, p := range j.Steps {
					if p.Started != nil && p.Completed != nil {
						job.Parts = append(job.Parts, Part{shortRef.ReplaceAllString(p.Name, "$1"), githubKind(p.Name), max(p.Completed.Sub(*p.Started), 0)})
					}
				}
				runs[i].Jobs = append(runs[i].Jobs, job)
			}
			if len(out.Jobs) < 100 {
				return nil
			}
		}
	})
	return runs, err
}

// A step without a name of its own has its command's, or its action's.
var (
	githubBefore = regexp.MustCompile(`^(Set up (job|runner)$|Initialize containers$|Pre |(Pull|Build) \S+$)`)
	githubAfter  = regexp.MustCompile(`^(Post |Complete (job|runner)$|Stop containers$)`)
	setupAction  = regexp.MustCompile(`^Run \S*(checkout|setup|cache|install|login|configure|download-artifact)\S*@\S+$`)
	afterAction  = regexp.MustCompile(`^Run \S*(upload-artifact|cache/save)\S*@\S+$`)
)

// shortRef cuts an action's commit, which hides its name in a table.
var shortRef = regexp.MustCompile(`(@[0-9a-f]{7})[0-9a-f]{33}\b`)

func githubKind(step string) Kind {
	switch {
	case githubAfter.MatchString(step), afterAction.MatchString(step):
		return After
	case githubBefore.MatchString(step), setupAction.MatchString(step):
		return Setup
	}
	return Work
}

// tracesPerJob is how many logs of a job are read for its sections: a log is
// large, and the forge has the job's times without it.
const tracesPerJob = 10

// GitLab reads a project's last n finished pipelines.
func GitLab(ctx context.Context, s Source, project string, n int) ([]Run, error) {
	base := "/projects/" + url.PathEscape(project)
	type pipeline struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	var list []pipeline
	for page := 1; len(list) < n; page++ {
		var out []pipeline
		if err := s.get(ctx, fmt.Sprintf("%s/pipelines?scope=finished&per_page=100&page=%d", base, page), &out); err != nil {
			return nil, err
		}
		list = append(list, out...)
		if len(out) < 100 {
			break
		}
	}
	list = list[:min(n, len(list))]
	runs := make([]Run, len(list))
	ids := make([][]int64, len(list))
	err := each(ctx, len(list), func(ctx context.Context, i int) error {
		runs[i] = Run{Workflow: "pipeline", Whole: list[i].Status == "success"}
		for page := 1; ; page++ {
			var out []struct {
				ID       int64      `json:"id"`
				Name     string     `json:"name"`
				Started  *time.Time `json:"started_at"`
				Finished *time.Time `json:"finished_at"`
				Queued   float64    `json:"queued_duration"`
			}
			if err := s.get(ctx, fmt.Sprintf("%s/pipelines/%d/jobs?scope[]=success&per_page=100&page=%d", base, list[i].ID, page), &out); err != nil {
				return err
			}
			for _, j := range out {
				if j.Started == nil || j.Finished == nil {
					continue
				}
				// Created with the pipeline, a job waits for those before it too.
				queued := j.Started.Add(-time.Duration(j.Queued * float64(time.Second)))
				runs[i].Jobs = append(runs[i].Jobs, Job{Name: j.Name, Queued: queued, Started: *j.Started, Ended: *j.Finished})
				ids[i] = append(ids[i], j.ID)
			}
			if len(out) < 100 {
				return nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	type log struct {
		job *Job
		id  int64
	}
	var logs []log
	read := map[string]int{}
	for i := range runs {
		for k := range runs[i].Jobs {
			j := &runs[i].Jobs[k]
			if read[j.Name]++; read[j.Name] <= tracesPerJob {
				logs = append(logs, log{j, ids[i][k]})
			}
		}
	}
	return runs, each(ctx, len(logs), func(ctx context.Context, i int) error {
		b, err := s.open(ctx, fmt.Sprintf("%s/jobs/%d/trace", base, logs[i].id))
		if se := (statusError{}); errors.As(err, &se) && (se.status == http.StatusNotFound || se.status == http.StatusForbidden || se.status == http.StatusUnauthorized) {
			return nil // erased, or not for this token: the job's times are still known
		} else if err != nil {
			return err
		}
		defer b.Close()
		logs[i].job.Parts, err = sections(b)
		return err
	})
}

// gitlabSections are those gitlab-runner writes itself. A job's own are in
// step_script.
var gitlabSections = map[string]Part{
	"prepare_executor":            {Name: "start the environment", Kind: Setup},
	"prepare_script":              {Name: "start the environment", Kind: Setup},
	"get_sources":                 {Name: "checkout", Kind: Setup},
	"restore_cache":               {Name: "restore the cache", Kind: Setup},
	"download_artifacts":          {Name: "download artifacts", Kind: Setup},
	"step_script":                 {Name: "script", Kind: Work},
	"build_script":                {Name: "script", Kind: Work},
	"after_script":                {Name: "after_script", Kind: Work},
	"archive_cache":               {Name: "save the cache", Kind: After},
	"archive_cache_on_failure":    {Name: "save the cache", Kind: After},
	"upload_artifacts_on_success": {Name: "upload artifacts", Kind: After},
	"cleanup_file_variables":      {Name: "clean up", Kind: After},
}

var sectionMark = regexp.MustCompile(`section_(start|end):(\d+):([A-Za-z0-9_.-]+)`)

// sections reads the parts of a job off its log. A line may be longer than
// any buffer, and is read in pieces: a mark comes at a line's start, or after
// another mark.
func sections(r io.Reader) ([]Part, error) {
	var parts []Part
	began := map[string]int64{}
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadSlice('\n')
		for _, m := range sectionMark.FindAllSubmatch(line, -1) {
			p, ours := gitlabSections[string(m[3])]
			at, _ := strconv.ParseInt(string(m[2]), 10, 64)
			if !ours {
				continue
			}
			if string(m[1]) == "start" {
				began[string(m[3])] = at
			} else if from, ok := began[string(m[3])]; ok {
				delete(began, string(m[3]))
				p.Took = time.Duration(max(at-from, 0)) * time.Second
				parts = append(parts, p)
			}
		}
		if err == io.EOF {
			return parts, nil
		} else if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}
