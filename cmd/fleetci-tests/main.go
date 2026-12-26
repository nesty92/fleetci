// fleetci-tests is what fleetci's test adapters ask, inside a job, which
// tests the change can't affect. It never runs a test.
//
//	fleetci-tests record -dir DIR -root CHECKOUT
//	fleetci-tests select -dir DIR -root CHECKOUT < tests > tests to skip
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nesty92/fleetci/internal/testselect"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "fleetci-tests:", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("record or select")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	root := fs.String("root", ".", "the checkout")
	dir := fs.String("dir", ".", "the adapters' folder")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "record":
		return record(*dir, testselect.Dir(*root))
	case "select":
		return choose(*dir, testselect.Dir(*root), in, out)
	}
	return fmt.Errorf("no command %q", args[0])
}

// record makes the evidence of the runs so far. Parallel workers each call
// it: one at a time, so the last has them all.
func record(dir string, root testselect.Dir) error {
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	e, err := testselect.FromPytest(dir, root, "")
	if err != nil {
		// Of some runs only, it would skip tests the others break.
		_ = os.Remove(filepath.Join(dir, "recorded"))
		return err
	}
	return write(filepath.Join(dir, "recorded"), e.Write)
}

func choose(dir string, root testselect.Dir, in io.Reader, out io.Writer) error {
	f, err := os.Open(filepath.Join(dir, "evidence"))
	if err != nil {
		return err
	}
	defer f.Close()
	e, err := testselect.Read(f)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, "rerun"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d, err := testselect.Select(e, root, e.Reported(strings.Split(string(b), "\n")))
	if err != nil {
		return err
	}
	// Only tests the tool found: the rest are gone, or not in this run.
	found := map[string]bool{}
	sc := bufio.NewScanner(in)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		found[sc.Text()] = true
	}
	if err := sc.Err(); err != nil {
		return err
	}
	var skip []string
	for _, t := range d.Skip {
		if found[t] {
			skip = append(skip, t)
		}
	}
	// For the history, and for whoever asks why.
	sum := testselect.Summary{Tests: len(found), Skip: len(skip), All: d.All}
	name := filepath.Join(dir, fmt.Sprintf("decision-%d.json", os.Getpid()))
	if err := write(name, func(w io.Writer) error { return json.NewEncoder(w).Encode(sum) }); err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	for _, t := range skip {
		fmt.Fprintln(w, t)
	}
	return w.Flush()
}

func write(file string, f func(io.Writer) error) error {
	w, err := os.CreateTemp(filepath.Dir(file), ".new")
	if err != nil {
		return err
	}
	if err := errors.Join(f(w), w.Chmod(0o644), w.Close()); err != nil {
		return err
	}
	return os.Rename(w.Name(), file)
}
