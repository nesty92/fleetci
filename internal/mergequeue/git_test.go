package mergequeue

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type gitForge struct{ *world }

func (gitForge) Ref(n int) string { return "refs/pull/" + string(rune('0'+n)) + "/head" }

type remoteForge struct {
	gitForge
	url string
}

func (f remoteForge) Remote(context.Context) (string, string, error) { return f.url, "", nil }

// The git side against a real repository: what it merges, that it does so the
// same way twice, and that it only ever moves the branch forward.
func TestGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	origin, work := filepath.Join(dir, "origin.git"), filepath.Join(dir, "work")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "--bare", "-b", "main", origin)
	run("-C", origin, "config", "uploadpack.allowFilter", "true")
	run("-C", origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	run("clone", "-q", origin, work)
	write := func(f, text string) {
		if err := os.WriteFile(filepath.Join(work, f), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(ref string) string {
		run("-C", work, "add", "-A")
		run("-C", work, "commit", "-qm", ref)
		run("-C", work, "push", "-q", "origin", "HEAD:"+ref)
		return run("-C", work, "rev-parse", "HEAD")
	}
	write("shared", "1\n2\n3\n")
	base := commit("refs/heads/main")
	item1 := &item{Change: Change{Number: 1, Title: "one"}, Queued: time.Unix(1_800_000_000, 0)}
	write("one", "x")
	write("shared", "changed\n2\n3\n")
	item1.Head = commit("refs/pull/1/head")
	run("-C", work, "checkout", "-q", "--detach", base)
	item2 := &item{Change: Change{Number: 2, Title: "two"}, Queued: item1.Queued}
	write("two", "y")
	item2.Head = commit("refs/pull/2/head")
	run("-C", work, "checkout", "-q", "--detach", base)
	item3 := &item{Change: Change{Number: 3, Title: "three"}, Queued: item1.Queued}
	write("shared", "otherwise\n2\n3\n")
	item3.Head = commit("refs/pull/3/head")

	ctx := t.Context()
	g := &gitRepo{dir: filepath.Join(dir, "queue"), forge: remoteForge{url: "file://" + origin}}
	tip, have, err := g.fetch(ctx, "main", []Change{item1.Change, item2.Change, {Number: 3, Head: base}})
	if err != nil || tip != base || !have[1] || !have[2] || have[3] {
		t.Fatalf("fetch: %s %v %v", tip, have, err)
	}
	if files, err := g.files(ctx, tip, item1.Head); err != nil || strings.Join(files, " ") != "one shared" {
		t.Errorf("files: %q %v", files, err)
	}
	m1, err := g.merge(ctx, tip, item1)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := g.merge(ctx, tip, item1)
	if again != m1 {
		t.Errorf("merged twice: %v and %v", m1, again)
	}
	if _, err := g.merge(ctx, m1.Commit, item3); !errors.Is(err, errConflict) {
		t.Errorf("a conflict gave %v", err)
	}
	m12, err := g.merge(ctx, m1.Commit, item2)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := g.merge(ctx, tip, item2)
	if err != nil {
		t.Fatal(err)
	}
	if m21, err := g.merge(ctx, m2.Commit, item1); err != nil || m21.Tree != m12.Tree || m21.Commit == m12.Commit {
		t.Errorf("the other way round: %v and %v, %v", m21, m12, err)
	}
	branch := Prefix + "main/2-x"
	if err := g.push(ctx, branch, m12.Commit); err != nil {
		t.Fatal(err)
	}
	if got := run("-C", origin, "rev-parse", branch); got != m12.Commit {
		t.Errorf("pushed %s", got)
	}
	if err := g.land(ctx, "main", m1.Commit); err != nil {
		t.Fatal(err)
	}
	if err := g.land(ctx, "main", m12.Commit); err != nil {
		t.Fatal(err)
	}
	// Built on what main no longer is.
	if err := g.land(ctx, "main", m2.Commit); err == nil {
		t.Error("main went back")
	}
	if got := run("-C", origin, "log", "--first-parent", "--format=%s", "main"); got != "Merge #2: two\nMerge #1: one\nrefs/heads/main" {
		t.Errorf("main has %q", got)
	}
	tip, _, err = g.fetch(ctx, "main", nil)
	if err != nil || tip != m12.Commit {
		t.Fatalf("fetch: %s %v", tip, err)
	}
	for commit, want := range map[string]bool{item1.Head: true, m1.Commit: true, item3.Head: false} {
		if got, err := g.contains(ctx, tip, commit); err != nil || got != want {
			t.Errorf("contains %s: %v %v", commit, got, err)
		}
	}
	if err := g.remove(ctx, []string{branch, Prefix + "main/gone"}); err != nil {
		t.Error(err)
	}
	if err := g.remove(ctx, []string{"main"}); err == nil {
		t.Error("removed main")
	}
	if out := run("-C", origin, "branch", "--format=%(refname:short)"); out != "main" {
		t.Errorf("left %q", out)
	}
}
