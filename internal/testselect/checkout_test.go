package testselect

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Files agrees with git, for each version of its index.
func TestDirAgreesWithGit(t *testing.T) {
	for _, v := range []string{"2", "3", "4"} {
		d := t.TempDir()
		git := func(args ...string) string {
			t.Helper()
			c := exec.Command("git", append([]string{"-C", d, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
			return string(out)
		}
		git("init", "-q")
		for _, p := range []string{"a", "dir/abcdefg", "dir/abcdefgh", "dir/deeper/and deeper/ü.py", "z.txt", strings.Repeat("long/", 60) + "x", strings.Repeat("d", 200)} {
			f := filepath.Join(d, p)
			_ = os.MkdirAll(filepath.Dir(f), 0o755)
			if err := os.WriteFile(f, []byte("text of "+p), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git("add", ".")
		if v == "3" { // only an extended flag makes it 3
			if err := os.WriteFile(filepath.Join(d, "later"), []byte("l"), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", "-N", "later")
		} else {
			git("update-index", "--index-version", v)
		}
		if b, _ := os.ReadFile(filepath.Join(d, ".git/index")); string(b[7]+'0') != v {
			t.Fatalf("index version %d, want %s", b[7], v)
		}
		got, err := Dir(d).Files()
		if err != nil {
			t.Fatalf("version %s: %v", v, err)
		}
		n := 0
		for p := range strings.SplitSeq(strings.TrimSuffix(git("ls-files", "-z"), "\x00"), "\x00") {
			n++
			if want := strings.TrimSpace(git("hash-object", p)); got[p] != want {
				t.Errorf("version %s: %s is %q, want %s", v, p, got[p], want)
			}
		}
		if len(got) != n {
			t.Errorf("version %s: %d files, want %d", v, len(got), n)
		}
		_ = os.Remove(filepath.Join(d, "a"))
		_ = os.WriteFile(filepath.Join(d, "z.txt"), []byte("changed"), 0o644)
		now, err := Dir(d).Files()
		if c := changed(got, now); err != nil || strings.Join(c, " ") != "a z.txt" {
			t.Errorf("version %s: changed %v, %v", v, c, err)
		}
	}
}

func FuzzReadIndex(f *testing.F) {
	f.Add([]byte("DIRC\x00\x00\x00\x04\x00\x00\x00\x01"))
	f.Fuzz(func(t *testing.T, b []byte) { _, _ = readIndex(b) })
}
