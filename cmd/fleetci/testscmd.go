package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/nesty92/fleetci/internal/fleetci"
	"github.com/nesty92/fleetci/internal/testhistory"
)

// testsCmd prints the tests worth a look: those failing now, those that
// passed and failed on the same code, and the slowest; then the jobs that
// left no report.
func testsCmd(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("tests", flag.ExitOnError)
	path := configFlag(fs)
	file := fs.String("file", "", "the tests database; default fleetci.toml's tests_file")
	project := fs.String("project", "", "only the projects whose name holds this")
	test := fs.String("test", "", "only the tests whose suite or name holds this")
	n := fs.Int("n", 10, "how many of each")
	forks := fs.Bool("forks", false, "count the runs of forks' pull requests too")
	_ = fs.Parse(args)
	if *file == "" {
		c, err := fleetci.Load(*path)
		if err != nil {
			return err
		}
		if *file = c.TestsFile; *file == "" {
			return errors.New("no tests are kept: set tests_file in fleetci.toml")
		}
	}
	v, err := testhistory.File(*file).Read(context.Background(), testhistory.Query{Project: *project, Test: *test, Forks: *forks})
	if err != nil {
		return err
	}
	if len(v.Jobs) == 0 {
		fmt.Fprintln(out, "no jobs yet in", *file)
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	list := func(title, head string, tests []testhistory.Test, what func(testhistory.Test) string) {
		if len(tests) == 0 {
			return
		}
		fmt.Fprintf(tw, "%s\t%s\tPROJECT\tJOB\n", title, head)
		for _, t := range tests[:min(len(tests), *n)] {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", label(t), what(t), t.Project, t.Job)
		}
		fmt.Fprintln(tw)
	}
	list("FAILING", "SINCE", testhistory.Worst(v.Tests, func(t testhistory.Test) int { return t.Failing }),
		func(t testhistory.Test) string { return fmt.Sprintf("last %d of %d runs", t.Failing, t.Runs) })
	list("FLAKY", "PASSED AND FAILED ON THE SAME CODE", testhistory.Worst(v.Tests, func(t testhistory.Test) int { return t.Flaky }),
		func(t testhistory.Test) string { return fmt.Sprintf("%d times in %d runs", t.Flaky, t.Runs) })
	list("SLOWEST", "TAKES", testhistory.Worst(v.Tests, func(t testhistory.Test) time.Duration { return t.Took }),
		func(t testhistory.Test) string { return t.Took.Round(10 * time.Millisecond).String() })
	head := false
	for _, j := range v.Jobs {
		if j.Chosen == 0 || j.Had == 0 {
			continue
		}
		if !head {
			fmt.Fprintln(tw, "TESTS A CHANGE CAN'T AFFECT\tRUNS\tFAILED THOUGH TO BE SKIPPED")
			head = true
		}
		fmt.Fprintf(tw, "%s %s: %d%%\t%d\t%d\n", j.Project, j.Job, 100*j.Skipped/j.Had, j.Chosen, len(j.Wrong))
		for _, w := range j.Wrong[:min(len(j.Wrong), *n)] {
			fmt.Fprintf(tw, "  %s\n", w)
		}
	}
	if head {
		fmt.Fprintln(tw)
	}
	for _, j := range v.Jobs {
		if j.Tests == 0 {
			fmt.Fprintf(tw, "no report from\t%s %s\n", j.Project, j.Job)
		}
	}
	return nil
}

func label(t testhistory.Test) string {
	if t.Suite == "" {
		return t.Name
	}
	return t.Suite + " " + t.Name
}
