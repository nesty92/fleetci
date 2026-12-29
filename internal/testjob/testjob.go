// Package testjob gives a job what lets its own test tool skip the tests its
// change can't affect, and takes back what the job learned. A job's command
// never changes: the tool finds fleetci's adapter in a folder on its path.
//
// The default branch's jobs run every test, and record what each needs. A
// job of the same name on any other branch then skips by that, or with
// Compare runs everything and says what skipping would have missed. Without
// evidence, and on any trouble, every test runs.
package testjob

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nesty92/fleetci/internal/testhistory"
	"github.com/nesty92/fleetci/internal/testselect"
)

// Mode is the skip_tests setting.
type Mode string

const (
	Off     Mode = "" // the default
	Compare Mode = "compare"
	On      Mode = "on"
)

// Validate checks the setting.
func (m Mode) Validate() error {
	switch m {
	case Off, "off", Compare, On:
		return nil
	}
	return fmt.Errorf("skip_tests %q: want off, compare or on", string(m))
}

// Active says whether jobs get anything.
func (m Mode) Active() bool { return m == Compare || m == On }

const (
	maxAge     = 14 * 24 * time.Hour // of evidence; a job's image and tools drift from it
	maxLearned = 128 << 20           // bytes a job may give back
	timeout    = 20 * time.Second
)

// Job is a job about to run, by the forge's word.
type Job struct {
	testhistory.Job
	// Default is set for a run of the default branch's own code.
	Default bool
	// Whole is set for a run that must have every test: a tag's, a merge
	// queue's.
	Whole bool
}

// Kit is what a job gets.
type Kit struct {
	mode     string
	evidence []byte
	rerun    []string
}

// For is the kit of a job, nil for none.
func (m Mode) For(ctx context.Context, f testhistory.File, j Job) (*Kit, error) {
	if !m.Active() || f == "" || j.Whole {
		return nil, nil
	}
	if j.Default {
		if !j.Trusted {
			return nil, nil
		}
		return &Kit{mode: testselect.Record}, nil
	}
	data, err := f.Evidence(ctx, j.Job, time.Now().Add(-maxAge))
	if err != nil || data == nil {
		return nil, err
	}
	k := &Kit{mode: testselect.Skip, evidence: data}
	if m == Compare {
		k.mode = testselect.Compare
	}
	v, err := f.Read(ctx, testhistory.Query{Project: j.Project})
	if err != nil {
		return nil, err
	}
	for _, t := range v.Tests {
		if t.Forge == j.Forge && t.Project == j.Project && (t.Failing > 0 || t.Flaky > 0) {
			k.rerun = append(k.rerun, t.Suite+"\t"+t.Name)
		}
	}
	return k, nil
}

// Install puts the kit in dir on the VM: a path, in which sh expands $HOME.
// A job of any user may write there.
func (k *Kit) Install(ctx context.Context, sh testhistory.Shell, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var machine bytes.Buffer
	if err := sh(ctx, "uname -m\n", nil, &machine); err != nil {
		return err
	}
	kit, err := testselect.Kit(machine.String(), k.mode, k.evidence, k.rerun)
	if err != nil {
		return err
	}
	script := fmt.Sprintf("set -e; d=\"%s\"; rm -rf \"$d\"; mkdir -p \"$d\"; tar -xzf - -C \"$d\"; chmod 777 \"$d\"", dir)
	return sh(ctx, script, bytes.NewReader(kit), io.Discard)
}

// Learned is what a job gave back.
type Learned struct {
	Choice   testhistory.Choice
	evidence []byte
}

// Collect reads what the job left in dir, and removes it: a VM may be used
// again. What a container's root wrote there takes sudo.
func (k *Kit) Collect(ctx context.Context, sh testhistory.Shell, dir string) (Learned, error) {
	var l Learned
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	go func() {
		err := sh(ctx, fmt.Sprintf("cd \"%s\" && set -- && for f in recorded decision-*.json wrong-*.json; do if [ -f \"$f\" ] && [ ! -L \"$f\" ]; then set -- \"$@\" \"$f\"; fi; done\n[ $# -eq 0 ] || tar -cf - \"$@\"\nd=\"%s\"; cd /; rm -rf \"$d\" 2>/dev/null || sudo -n rm -rf \"$d\" 2>/dev/null || true\n", dir, dir), nil, w)
		_ = w.CloseWithError(err) // nil is the end
	}()
	in := tar.NewReader(io.LimitReader(r, maxLearned))
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			return l, nil
		} else if err != nil {
			return Learned{}, err
		}
		b, err := io.ReadAll(in)
		if err != nil {
			return Learned{}, err
		}
		switch {
		case h.Name == "recorded" && k.mode == testselect.Record:
			l.evidence = b
		case strings.HasPrefix(h.Name, "decision-") && k.mode != testselect.Record:
			var s testselect.Summary
			if err := json.Unmarshal(b, &s); err != nil {
				return Learned{}, err
			}
			if s.Tests < 0 || s.Skip < 0 || s.Skip > s.Tests || s.Tests > 10_000_000 {
				return Learned{}, errors.New("a choice that can't be")
			}
			l.Choice.Mode = k.mode
			l.Choice.Tests += s.Tests
			l.Choice.Skipped += s.Skip
		case strings.HasPrefix(h.Name, "wrong-") && k.mode == testselect.Compare:
			var names []string
			if err := json.Unmarshal(b, &names); err != nil {
				return Learned{}, err
			}
			for _, n := range names {
				if len(l.Choice.Wrong) < 100 {
					l.Choice.Wrong = append(l.Choice.Wrong, testhistory.Clean(n))
				}
			}
		}
	}
}

// Keep keeps what a job recorded, when it passed: tests that didn't all run,
// or failed, say less than the evidence there is.
func (l Learned) Keep(ctx context.Context, f testhistory.File, j Job, passed bool) (bool, error) {
	if len(l.evidence) == 0 || !passed || !j.Default || !j.Trusted || j.Whole {
		return false, nil
	}
	if _, err := testselect.Read(bytes.NewReader(l.evidence)); err != nil {
		return false, err
	}
	return true, f.KeepEvidence(ctx, j.Job, l.evidence)
}
