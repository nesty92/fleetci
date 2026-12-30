package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/go-hclog"
)

// Spec is a queue to run.
type Spec struct {
	Forge    Forge
	Settings Settings
}

// Serve runs the queues until ctx ends, looking at each every so often. The
// file keeps their state and history; the clones are in a folder beside it.
func Serve(ctx context.Context, file string, every time.Duration, specs []Spec, log hclog.Logger) error {
	st, err := openStore(ctx, file, true, log)
	if err != nil {
		return err
	}
	defer st.db.Close()
	lock, err := os.OpenFile(file+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("%s is another merge queue's: %w", file, err)
	}
	seen := map[string]bool{}
	var qs []*Queue
	for _, s := range specs {
		name := s.Forge.Name()
		if s.Settings.Branch != "" {
			name += " " + s.Settings.Branch
		}
		if seen[name] {
			return fmt.Errorf("two queues for %s", name)
		}
		seen[name] = true
		dir := filepath.Join(filepath.Dir(file), "merge-queue-git", unsafeName.ReplaceAllString(name, "_"))
		qs = append(qs, &Queue{name: name, set: s.Settings, forge: s.Forge, repo: &gitRepo{dir: dir, forge: s.Forge}, store: st,
			spec: newSpeculator(name, s.Settings.Runs), log: log.With("queue", name), now: time.Now})
	}
	var wg sync.WaitGroup
	for _, q := range qs {
		wg.Go(func() {
			last := ""
			for {
				err := q.Round(ctx)
				if ctx.Err() != nil {
					return
				}
				// The same trouble is said once.
				if msg := fmt.Sprint(err); err != nil && msg != last {
					q.log.Error("the round was cut short; the next goes on", "err", err)
					last = msg
				} else if err == nil {
					last = ""
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(every):
				}
			}
		})
	}
	wg.Wait()
	return nil
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9.-]+`)

// Validate checks the settings, and fills in the defaults.
func (s *Settings) Validate() error {
	if s.Runs == 0 {
		s.Runs = 4
	}
	if s.NoRun == 0 {
		s.NoRun = 10 * time.Minute
	}
	if s.Timeout == 0 {
		s.Timeout = 2 * time.Hour
	}
	switch {
	case s.Runs < 0 || s.Runs > 100:
		return errors.New("runs: want 1 to 100")
	case s.Timeout < 0:
		return errors.New("timeout: want more than 0")
	case strings.HasPrefix(s.Branch, Prefix) || strings.ContainsAny(s.Branch, " :+^~?*[\\") || strings.HasPrefix(s.Branch, "-"):
		return fmt.Errorf("branch %q can't have a queue", s.Branch)
	}
	return nil
}
