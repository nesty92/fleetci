package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/github"
	"github.com/nesty92/fleetci/internal/gitlab"
	"github.com/nesty92/fleetci/internal/mergequeue"
)

const defaultQueueConfig = "/etc/fleetci/merge-queue.toml"

// queueConfig is merge-queue.toml. It is a file of its own, for a process of
// its own: its tokens may write, and what runs the jobs shouldn't have them.
type queueConfig struct {
	File         string        `toml:"file"`
	PollInterval time.Duration `toml:"poll_interval"`
	Queues       []queueTable  `toml:"queue"`
}

type queueTable struct {
	Forge   string `toml:"forge"`
	Project string `toml:"project"`
	URL     string `toml:"url"`
	Branch  string `toml:"branch"`
	Label   string `toml:"label"`

	TokenFile         string `toml:"token_file"`
	AppID             int64  `toml:"app_id"`
	AppPrivateKeyFile string `toml:"app_private_key_file"`

	Runs    int           `toml:"runs"`
	Timeout time.Duration `toml:"timeout"`
}

func loadQueues(path string) (queueConfig, error) {
	c := queueConfig{File: "/var/lib/fleetci/merge-queue.db", PollInterval: 15 * time.Second}
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return c, fmt.Errorf("%s: unknown key %s", path, u[0])
	}
	if c.PollInterval < time.Second {
		return c, fmt.Errorf("%s: poll_interval: want 1s or more", path)
	}
	if len(c.Queues) == 0 {
		return c, fmt.Errorf("%s: no [[queue]]", path)
	}
	rel := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(filepath.Dir(path), p)
	}
	c.File = rel(c.File)
	for i := range c.Queues {
		q := &c.Queues[i]
		q.TokenFile, q.AppPrivateKeyFile = rel(q.TokenFile), rel(q.AppPrivateKeyFile)
		q.Label = cmp.Or(q.Label, "merge-queue")
	}
	return c, nil
}

func (q queueTable) spec() (mergequeue.Spec, error) {
	s := mergequeue.Spec{Settings: mergequeue.Settings{Branch: q.Branch, Runs: q.Runs, Timeout: q.Timeout}}
	err := s.Settings.Validate()
	if err != nil {
		return s, err
	}
	switch q.Forge {
	case "github":
		s.Forge, err = github.NewQueueForge(github.Config{TokenFile: q.TokenFile, AppID: q.AppID, AppPrivateKeyFile: q.AppPrivateKeyFile, APIURL: q.URL}, q.Project, q.Label)
	case "gitlab":
		if q.AppID != 0 || q.AppPrivateKeyFile != "" {
			return s, errors.New("app_id and app_private_key_file are GitHub's")
		}
		s.Forge, err = gitlab.NewQueueForge(q.URL, q.Project, q.Label, q.TokenFile)
	default:
		err = fmt.Errorf(`forge %q: want "github" or "gitlab"`, q.Forge)
	}
	return s, err
}

// mergeQueueCmd runs the merge queues of merge-queue.toml, or says how they
// are doing.
func mergeQueueCmd(args []string, out io.Writer) error {
	status := len(args) > 0 && args[0] == "status"
	if status {
		args = args[1:]
	}
	fs := flag.NewFlagSet("merge-queue", flag.ExitOnError)
	path := fs.String("config", defaultQueueConfig, "merge-queue.toml")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("merge-queue %s: want nothing, or status", fs.Arg(0))
	}
	c, err := loadQueues(*path)
	if err != nil {
		return err
	}
	if status {
		reports, err := mergequeue.Read(context.Background(), c.File)
		if err != nil {
			return err
		}
		printQueues(out, reports, time.Now())
		return nil
	}
	var specs []mergequeue.Spec
	for _, q := range c.Queues {
		s, err := q.spec()
		if err != nil {
			return fmt.Errorf("%s: queue %s: %w", *path, q.Project, err)
		}
		specs = append(specs, s)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := hclog.New(&hclog.LoggerOptions{Name: "fleetci.merge-queue", Output: os.Stderr, Level: hclog.Info})
	log.Info("merge queue running", "queues", len(specs), "file", c.File)
	return mergequeue.Serve(ctx, c.File, c.PollInterval, specs, log)
}

func printQueues(out io.Writer, reports []mergequeue.Report, now time.Time) {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	ago := func(t time.Time) string { return now.Sub(t).Round(time.Second).String() }
	for n, r := range reports {
		if n > 0 {
			fmt.Fprintln(tw)
		}
		fmt.Fprintf(tw, "%s, seen %s ago\n", r.Name, ago(r.At))
		if r.Error != "" {
			fmt.Fprintf(tw, "in trouble: %s\n", r.Error)
		}
		if len(r.Open) == 0 {
			fmt.Fprintln(tw, "nothing waits")
		} else {
			fmt.Fprintln(tw, "CHANGE\tWAITS\tTESTED\tTITLE")
		}
		for _, o := range r.Open {
			fmt.Fprintf(tw, "#%d\t%s\t%s\t%s\n", o.Number, ago(o.Since), cmp.Or(strings.Join(o.Runs, ", "), "not yet"), clean(o.Title))
		}
		if r.Merged+r.Failed+r.Withdrawn == 0 {
			continue
		}
		fmt.Fprintf(tw, "so far: %d merged (%d before their turn), %d failed, %d taken out\n", r.Merged, r.Bypassed, r.Failed, r.Withdrawn)
		if r.Merged > 0 {
			fmt.Fprintf(tw, "from queued to merged: half within %s, 95%% within %s; %.2f CI runs a merge\n", r.Median, r.Slowest5, float64(r.Runs)/float64(r.Merged))
		}
		fmt.Fprintf(tw, "CI runs: %d, %s in all, %d stopped before their end\n", r.Runs, r.RunTime, r.Wasted)
	}
}

// clean keeps a title's control characters off the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r >= 0x80 && r < 0xa0 {
			return ' '
		}
		return r
	}, s)
}
