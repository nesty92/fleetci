package mergequeue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// errRefused is a push the forge will never take, for what is in it.
var errRefused = errors.New("push refused")

// gitRepo is a bare clone of the project. Merges are made in it without a
// checkout (git merge-tree, git 2.38 or later), so nothing of a change runs.
type gitRepo struct {
	dir   string
	forge Forge
}

// git runs git, on no settings but its own. sign adds the forge's credential,
// by the environment: never in an argument or a file.
func (g *gitRepo) git(ctx context.Context, sign bool, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", g.dir, "-c", "core.hooksPath=/dev/null", "-c", "gc.auto=0"}, args...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}, env...)
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	if sign {
		_, header, err := g.forge.Remote(ctx)
		if err != nil {
			return "", err
		}
		if header != "" {
			cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header)
		}
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errs.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// exit is a git command's exit status, 0 for another error.
func exit(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return 0
}

func (g *gitRepo) fetch(ctx context.Context, branch string, changes []Change) (string, map[int]bool, error) {
	if _, err := os.Stat(filepath.Join(g.dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(g.dir, 0o700); err != nil {
			return "", nil, err
		}
		if _, err := g.git(ctx, false, nil, "init", "-q", "--bare"); err != nil {
			return "", nil, err
		}
	}
	url, _, err := g.forge.Remote(ctx)
	if err != nil {
		return "", nil, err
	}
	// The remote's name lets git fetch a file it left out later on.
	for _, kv := range [][2]string{{"remote.origin.url", url}, {"remote.origin.promisor", "true"}, {"remote.origin.partialCloneFilter", "blob:none"}} {
		if _, err := g.git(ctx, false, nil, "config", kv[0], kv[1]); err != nil {
			return "", nil, err
		}
	}
	args := []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--filter=blob:none", "origin", "+refs/heads/" + branch + ":refs/queue/tip"}
	for _, c := range changes {
		args = append(args, fmt.Sprintf("+%s:refs/queue/%d", g.forge.Ref(c.Number), c.Number))
	}
	if _, err := g.git(ctx, true, nil, args...); err != nil {
		return "", nil, err
	}
	tip, err := g.git(ctx, false, nil, "rev-parse", "refs/queue/tip")
	if err != nil {
		return "", nil, err
	}
	have := map[int]bool{}
	for _, c := range changes {
		// The ref may be behind what the forge's API says, for a moment.
		at, err := g.git(ctx, false, nil, "rev-parse", fmt.Sprintf("refs/queue/%d", c.Number))
		if err != nil {
			return "", nil, err
		}
		have[c.Number] = at == c.Head
	}
	return tip, have, nil
}

func (g *gitRepo) contains(ctx context.Context, tip, commit string) (bool, error) {
	_, err := g.git(ctx, true, nil, "merge-base", "--is-ancestor", commit, tip)
	if exit(err) == 1 {
		return false, nil
	}
	return err == nil, err
}

func (g *gitRepo) files(ctx context.Context, tip, head string) ([]string, error) {
	out, err := g.git(ctx, true, nil, "diff", "--name-only", "--no-renames", "-z", tip+"..."+head)
	if err != nil {
		if strings.Contains(err.Error(), "no merge base") {
			return nil, nil // merging says so too
		}
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

func (g *gitRepo) merge(ctx context.Context, onto string, i *item) (merged, error) {
	out, err := g.git(ctx, true, nil, "merge-tree", "--write-tree", "--no-messages", onto, i.Head)
	if exit(err) == 1 || err != nil && strings.Contains(err.Error(), "unrelated histories") {
		return merged{}, errConflict
	} else if err != nil {
		return merged{}, err
	}
	at := fmt.Sprintf("%d +0000", i.Queued.Unix())
	id := []string{"GIT_AUTHOR_NAME=fleetci merge queue", "GIT_AUTHOR_EMAIL=merge-queue@fleetci.invalid", "GIT_AUTHOR_DATE=" + at,
		"GIT_COMMITTER_NAME=fleetci merge queue", "GIT_COMMITTER_EMAIL=merge-queue@fleetci.invalid", "GIT_COMMITTER_DATE=" + at}
	title, _, _ := strings.Cut(i.Title, "\n")
	commit, err := g.git(ctx, false, id, "commit-tree", out, "-p", onto, "-p", i.Head, "-m", fmt.Sprintf("Merge #%d: %s", i.Number, title))
	return merged{Commit: commit, Tree: out}, err
}

func (g *gitRepo) push(ctx context.Context, branch, commit string) error {
	_, err := g.git(ctx, true, nil, "push", "-q", "origin", "+"+commit+":refs/heads/"+branch)
	if err != nil {
		// GitHub's words to a token or App that may not write workflows.
		for l := range strings.Lines(err.Error()) {
			if _, why, ok := strings.Cut(l, "refusing to allow "); ok {
				return fmt.Errorf("%w: refusing to allow %s", errRefused, strings.TrimSuffix(strings.TrimSpace(why), ")"))
			}
		}
	}
	return err
}

func (g *gitRepo) land(ctx context.Context, branch, commit string) error {
	_, err := g.git(ctx, true, nil, "push", "-q", "origin", commit+":refs/heads/"+branch)
	return err
}

func (g *gitRepo) remove(ctx context.Context, branches []string) error {
	args := []string{"push", "-q", "origin"}
	for _, b := range branches {
		if !strings.HasPrefix(b, Prefix) {
			return fmt.Errorf("%q isn't the queue's to remove", b)
		}
		// Another path may test the same commit still.
		args = append(args, ":refs/heads/"+b)
	}
	_, err := g.git(ctx, true, nil, args...)
	if err != nil && strings.Contains(err.Error(), "remote ref does not exist") && len(branches) == 1 {
		return nil
	} else if err != nil && len(branches) > 1 {
		// One that is gone fails them all: one by one, then.
		var errs []error
		for _, b := range branches {
			errs = append(errs, g.remove(ctx, []string{b}))
		}
		return errors.Join(errs...)
	}
	return err
}
