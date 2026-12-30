package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nesty92/fleetci/internal/citimes"
)

// timesCmd says where a project's CI time goes.
func timesCmd(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("times", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: fleetci times [flags] github|gitlab <project>")
		fs.PrintDefaults()
	}
	runs := fs.Int("runs", 50, "how many of the last runs or pipelines to read")
	tokenFile := fs.String("token-file", "", "a token that may read the project's CI; a public project needs none")
	api := fs.String("url", "", "the API's address, of a server of your own")
	_ = fs.Parse(args)
	if fs.NArg() != 2 {
		fs.Usage()
		return errors.New("times: want a forge and a project, such as github acme/shop")
	}
	forge, project := fs.Arg(0), fs.Arg(1)
	if *runs < 1 || *runs > 1000 {
		return errors.New("times: -runs: want 1 to 1000")
	}
	if !strings.Contains(project, "/") || strings.ContainsAny(project, " ?#%") {
		return fmt.Errorf("times: project %q: want owner/name", project)
	}
	s := citimes.Source{HTTP: &http.Client{Timeout: time.Minute}}
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		s.Token = strings.TrimSpace(string(b))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var got []citimes.Run
	var err error
	switch forge {
	case "github":
		s.API = cmp.Or(*api, "https://api.github.com")
		got, err = citimes.GitHub(ctx, s, project, *runs)
	case "gitlab":
		s.API = cmp.Or(*api, "https://gitlab.com/api/v4")
		got, err = citimes.GitLab(ctx, s, project, *runs)
	default:
		return fmt.Errorf("times: forge %q: want github or gitlab", forge)
	}
	if err != nil {
		return err
	}
	printTimes(out, project, len(got), citimes.Of(got))
	return nil
}

// top is how many jobs and steps are listed.
const top = 12

func printTimes(out io.Writer, project string, runs int, r citimes.Report) {
	if len(r.Jobs) == 0 {
		fmt.Fprintf(out, "%s: no job succeeded in the last %d runs\n", project, runs)
		return
	}
	d := func(d time.Duration) string { return d.Round(time.Second).String() }
	fmt.Fprintf(out, "%s: the last %d runs, %s to %s, %s on machines. Jobs that succeeded.\n\n", project, runs,
		r.From.Format(time.DateOnly), r.To.Format(time.DateOnly), r.Total.Round(time.Minute))
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if len(r.Workflows) > 0 {
		fmt.Fprintln(tw, "WORKFLOW\tRUNS\tHALF WITHIN\t90% WITHIN\tENDS LAST")
		for _, w := range r.Workflows {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n", clean(w.Name), w.Runs, d(w.Took.Half), d(w.Took.Most), clean(w.Last))
		}
		fmt.Fprintln(tw)
	}
	fmt.Fprintln(tw, "JOB\tRUNS\tWAIT\tHALF WITHIN\t90% WITHIN\tSETUP\tOF ALL")
	for _, j := range r.Jobs[:min(top, len(r.Jobs))] {
		setup := "-"
		if j.Known() {
			setup = fmt.Sprintf("%.0f%%", j.Setup*100)
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%.0f%%\n", clean(j.Workflow+" / "+j.Name), j.Runs, d(j.Wait.Half), d(j.Took.Half), d(j.Took.Most), setup, 100*float64(j.Total)/float64(max(r.Total, 1)))
	}
	if n := len(r.Jobs) - top; n > 0 {
		fmt.Fprintf(tw, "and %d more\n", n)
	}
	if len(r.Parts) > 0 {
		fmt.Fprintln(tw, "\nSTEP\tJOB\tHALF WITHIN\t90% WITHIN\tOF ALL")
		for _, p := range r.Parts[:min(top, len(r.Parts))] {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.0f%%\n", short(clean(p.Name)), clean(p.Job), d(p.Took.Half), d(p.Took.Most), p.Share*100)
		}
	}
	_ = tw.Flush()
	if len(r.Look) > 0 {
		fmt.Fprintln(out, "\nWorth a look:")
		for _, l := range r.Look {
			fmt.Fprintln(out, "- "+clean(l))
		}
	}
}

func short(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:59]) + "…"
	}
	return s
}
