// Package testselect says which tests a change can't affect. It never runs a
// test: the language's own tool does, and skips what it is told.
//
// Evidence is recorded on the default branch, where every test runs: which
// tests ran which code, and what every file was. Select compares it with the
// checkout a job is about to test. What it can't tell, it doesn't skip.
package testselect

import (
	"bytes"
	"compress/gzip"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"slices"
)

// Evidence is what one run of every test showed.
type Evidence struct {
	Version int
	Tool    string // "pytest"
	// Commit is the code it was recorded on, for people.
	Commit string
	// Files is the hash of each file of the checkout, by path.
	Files map[string]string
	// Tests are the tests that passed: the only ones ever skipped.
	Tests []string
	// Code is, for each source file measured, what ran in it.
	Code map[string]*Source
	// Data is, for each other file tests opened, those tests.
	Data map[string][]int
	// Loaded are the files opened while no test ran.
	Loaded map[string]bool
	// Always are tests that are never skipped, as nothing can follow all
	// they do, and why.
	Always map[int]string
}

// Source is one measured file.
type Source struct {
	Text string
	// Blocks are the file's stretches of code that run together, in order.
	// Lines outside every block ran while loading the file, for every test.
	Blocks []Block
}

// Block is a stretch of lines, first to last, that loading the file didn't
// run: in most languages, the inside of a function.
type Block struct {
	First, Last int
	Tests       []int // of Evidence.Tests that ran any of it, and sorted
}

const version = 1

// maxEvidence bounds what Read takes in, unpacked.
const maxEvidence = 512 << 20

// Write packs the evidence.
func (e *Evidence) Write(w io.Writer) error {
	e.Version = version
	z := gzip.NewWriter(w)
	if err := gob.NewEncoder(z).Encode(e); err != nil {
		return err
	}
	return z.Close()
}

// Read unpacks evidence, and refuses another version's.
func Read(r io.Reader) (*Evidence, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("evidence: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(z, maxEvidence+1))
	if err != nil {
		return nil, fmt.Errorf("evidence: %w", err)
	}
	if len(b) > maxEvidence {
		return nil, errors.New("evidence: too large")
	}
	var e Evidence
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&e); err != nil {
		return nil, fmt.Errorf("evidence: %w", err)
	}
	if e.Version != version {
		return nil, fmt.Errorf("evidence: version %d, not %d", e.Version, version)
	}
	return &e, nil
}

// Lines is what coverage says of one file: for each line that ran, whether
// loading the file ran it, and the tests that did.
type Lines map[int]Line

type Line struct {
	Load  bool
	Tests []int
}

// blocks splits a file of n lines at the lines loading it ran.
func blocks(l Lines, n int) []Block {
	var out []Block
	for i := 1; i <= n; i++ {
		if l[i].Load {
			continue
		}
		b := Block{First: i}
		for i <= n && !l[i].Load {
			b.Tests = append(b.Tests, l[i].Tests...)
			i++
		}
		b.Last = i - 1
		slices.Sort(b.Tests)
		b.Tests = slices.Clip(slices.Compact(b.Tests))
		out = append(out, b)
	}
	return out
}
