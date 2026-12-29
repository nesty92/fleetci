package testhistory

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nesty92/fleetci/internal/testselect"
)

// Shell runs a POSIX sh script on the job's VM, with in, if not nil, as its
// input.
type Shell func(ctx context.Context, script string, in io.Reader, out io.Writer) error

// SSH is the Shell of a VM's connection.
func SSH(c *ssh.Client) Shell {
	return func(ctx context.Context, script string, in io.Reader, out io.Writer) error {
		s, err := c.NewSession()
		if err != nil {
			return err
		}
		defer s.Close()
		defer context.AfterFunc(ctx, func() { _ = s.Close() })()
		var stderr bytes.Buffer
		cmd := "sh -s"
		if in == nil {
			in = strings.NewReader(script)
		} else {
			cmd = "sh -c '" + strings.ReplaceAll(script, "'", `'\''`) + "'"
		}
		s.Stdin, s.Stdout, s.Stderr = in, out, &limited{w: &stderr, n: 1 << 10}
		if err := s.Run(cmd); err != nil {
			return errors.Join(ctx.Err(), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String())))
		}
		return nil
	}
}

// Place is where a finished job left its files.
type Place struct {
	Shell Shell
	// Dir is the job's checkout, or a pattern of sh's that matches it.
	Dir string
	// Job, for a job of gitlab-runner's Docker executor, is its ID: Dir is
	// in its containers' volumes.
	Job int64
	// Within is how long ago the job began: a file older than that isn't
	// this job's.
	Within time.Duration
}

const (
	collectTimeout = 10 * time.Second
	maxFiles       = 500       // reports of one job
	maxOutput      = 256 << 20 // bytes of them all
)

// find prints git's index and the files that look like reports, each after
// a line with its kind, size and path. Its arguments are the minutes the job
// took, its ID and its directory.
const find = `cd "$3" 2>/dev/null || exit 0
one() { s=$(wc -c < "$2") && printf '%s %d %s\n' "$1" "$s" "$2" && head -c "$s" "$2"; }
[ -f .git/index ] && one I .git/index
find . \( -name .git -o -name node_modules -o -name .venv -o -name vendor -o -name .cache \) -prune -o \
  -type f \( -name '*.xml' -o -name '*.json' -o -name '*.jsonl' \) -mmin "-$1" -size +0c -size -131072 -print 2>/dev/null |
head -n 5000 | while IFS= read -r f; do
  if head -c 4096 "$f" 2>/dev/null | grep -q -e '<testsuite' -e '"Action":'; then one F "$f"; fi
done
`

// inVolumes runs find where the job's containers saw their files: in one of
// gitlab-runner's helper image, which has the tools a job's image may lack.
const inVolumes = `c=$(docker ps -aq --filter "label=com.gitlab.gitlab-runner.job.id=$2" --filter name=predefined | head -n 1)
[ -n "$c" ] || exit 0
img=$(docker inspect -f '{{.Image}}' "$c") || exit 1
docker run -i --rm --network none --read-only --volumes-from "$c:ro" --entrypoint sh "$img" -s "$1" "$2" "$3" <<'FIND'
` + find + `FIND
`

var safeDir = regexp.MustCompile(`^[A-Za-z0-9_./*~$"{}-]+$`)

// Collect reads the test reports a finished job left. It is to be called
// after the job's last step and before its files go, and takes 10 seconds
// at most. A job that left none gives an empty Batch. What goes wrong with
// one report is in the Batch's Notes.
func Collect(ctx context.Context, p Place) (Batch, error) {
	if !safeDir.MatchString(p.Dir) {
		return Batch{}, fmt.Errorf("directory %q", p.Dir)
	}
	ctx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	body := find
	if p.Job != 0 {
		body = inVolumes
	}
	minutes := int(p.Within/time.Minute) + 2
	script := fmt.Sprintf("set -- %d %d %s\n{ %s} | gzip -1\n", minutes, p.Job, p.Dir, body)
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := p.Shell(ctx, script, nil, w)
		_ = w.CloseWithError(errors.Join(err, io.EOF))
		done <- err
	}()
	b, err := read(r)
	_ = r.Close()
	cancel()
	if serr := <-done; err == nil && serr != nil && !errors.Is(serr, context.Canceled) {
		err = serr
	}
	return b, err
}

// read takes in what find printed.
func read(r io.Reader) (Batch, error) {
	var b Batch
	z, err := gzip.NewReader(r)
	if err != nil {
		return b, err
	}
	in := bufio.NewReader(io.LimitReader(z, maxOutput))
	tracked := map[string]bool{}
	formats := map[string][]Result{} // a format's reports, together
	files := 0
	for {
		head, err := in.ReadString('\n')
		if errors.Is(err, io.EOF) && head == "" {
			break
		} else if err != nil {
			return b, fmt.Errorf("cut short: %w", err)
		}
		f := strings.SplitN(strings.TrimSuffix(head, "\n"), " ", 3)
		size, err := strconv.Atoi(f[min(1, len(f)-1)])
		if len(f) != 3 || err != nil || size < 0 {
			return b, fmt.Errorf("unexpected %.80q", head)
		}
		body := io.LimitReader(in, int64(size))
		name := path.Clean(f[2])
		switch {
		case f[0] == "I":
			idx, err := io.ReadAll(body)
			if err != nil {
				return b, err
			}
			if tracked, b.Code, err = testselect.Index(idx); err != nil {
				b.Notes = append(b.Notes, "which files git tracks isn't known: "+err.Error())
			}
		case tracked[name]:
			// A sample, or another's results kept in the repository.
		case files == maxFiles:
			b.Notes = append(b.Notes, "more reports than "+strconv.Itoa(maxFiles)+": the rest is left out")
			files++
		case files > maxFiles:
		default:
			files++
			rs, err := parseReport(body)
			if errors.Is(err, errNotReport) {
				break
			}
			if err != nil {
				b.Notes = append(b.Notes, Clean(name)+": "+Clean(err.Error()))
			}
			format := "xml"
			if path.Ext(name) != ".xml" {
				format = "json"
			}
			formats[format] = append(formats[format], rs...)
		}
		if _, err := io.Copy(io.Discard, body); err != nil {
			return b, err
		}
	}
	b.Results, err = merge(formats)
	return b, err
}

// merge makes one list of a job's reports. A test in two reports of one
// format ran twice; the same results in two formats are one run told twice,
// and the richer telling counts.
func merge(formats map[string][]Result) ([]Result, error) {
	var out results
	seen := map[string]bool{}
	for _, f := range []string{"json", "xml"} {
		var rs results
		for _, r := range formats[f] {
			if err := rs.add(r); err != nil {
				return rs.all, err
			}
		}
		for _, r := range rs.all {
			if f == "xml" && seen[r.Suite+" "+r.Name] {
				continue
			}
			if err := out.add(r); err != nil {
				return out.all, err
			}
			seen[r.Suite+" "+r.Name] = true
		}
	}
	return out.all, nil
}

// limited keeps the first n bytes written.
type limited struct {
	w io.Writer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	k := min(len(p), l.n)
	l.n -= k
	if _, err := l.w.Write(p[:k]); err != nil {
		return 0, err
	}
	return len(p), nil
}
