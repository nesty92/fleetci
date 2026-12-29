package testselect

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // git's own object names
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Dir is the checkout at a folder, a git working copy. It reads git's index
// itself: a job's image often has no git.
type Dir string

func (d Dir) Read(p string) (string, error) {
	b, err := os.ReadFile(filepath.Join(string(d), filepath.FromSlash(p)))
	return string(b), err
}

// Files hashes the files git tracks, as they are now in the folder. One git
// tracks that isn't there is left out.
func (d Dir) Files() (map[string]string, error) {
	gitDir := filepath.Join(string(d), ".git")
	if b, err := os.ReadFile(gitDir); err == nil { // a worktree's or submodule's
		p := strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
		if !filepath.IsAbs(p) {
			p = filepath.Join(string(d), p)
		}
		gitDir = p
	}
	b, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		return nil, err
	}
	entries, err := readIndex(b)
	if err != nil {
		return nil, fmt.Errorf("git index: %w", err)
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		full := filepath.Join(string(d), filepath.FromSlash(e.path))
		switch e.mode >> 12 {
		case 0o16: // a submodule: the commit it should be at
			out[e.path] = e.id
			continue
		case 0o12:
			to, err := os.Readlink(full)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, err
			}
			out[e.path] = "link " + to
			continue
		}
		b, err := os.ReadFile(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		h := sha1.New() //nolint:gosec
		fmt.Fprintf(h, "blob %d\x00", len(b))
		h.Write(b)
		out[e.path] = hex.EncodeToString(h.Sum(nil))
	}
	return out, nil
}

// Index says what git's index file has: its paths, and one hash of them all
// and their contents, the same for the same code on any branch or commit.
func Index(b []byte) (paths map[string]bool, code string, err error) {
	entries, err := readIndex(b)
	if err != nil {
		return nil, "", err
	}
	paths = make(map[string]bool, len(entries))
	h := sha256.New()
	for _, e := range entries {
		paths[e.path] = true
		fmt.Fprintf(h, "%o %s %s\x00", e.mode, e.id, e.path)
	}
	return paths, hex.EncodeToString(h.Sum(nil))[:40], nil
}

type entry struct {
	path, id string
	mode     uint32
}

// readIndex reads the entries of git's index, versions 2 to 4
// (gitformat-index).
func readIndex(b []byte) ([]entry, error) {
	bad := errors.New("cut short")
	if len(b) < 12 || string(b[:4]) != "DIRC" {
		return nil, errors.New("not an index")
	}
	v, n := binary.BigEndian.Uint32(b[4:]), int(binary.BigEndian.Uint32(b[8:]))
	if v < 2 || v > 4 {
		return nil, errors.New("version " + strconv.Itoa(int(v)))
	}
	var out []entry
	prev := ""
	at := 12
	for range n {
		start := at
		if len(b) < at+62 {
			return nil, bad
		}
		e := entry{mode: binary.BigEndian.Uint32(b[at+24:]), id: hex.EncodeToString(b[at+40 : at+60])}
		flags := binary.BigEndian.Uint16(b[at+60:])
		at += 62
		if flags&0x4000 != 0 {
			at += 2
		}
		if v == 4 {
			// The path drops some of the one before it, then adds its own.
			drop, more := 0, true
			for i := 0; more; i++ {
				if at >= len(b) || i > 4 {
					return nil, bad
				}
				if i > 0 {
					drop++
				}
				drop = drop<<7 | int(b[at]&0x7f)
				more = b[at]&0x80 != 0
				at++
			}
			end := bytes.IndexByte(b[min(at, len(b)):], 0)
			if end < 0 || drop > len(prev) {
				return nil, bad
			}
			e.path = prev[:len(prev)-drop] + string(b[at:at+end])
			at += end + 1
		} else {
			end := bytes.IndexByte(b[min(at, len(b)):], 0)
			if end < 0 {
				return nil, bad
			}
			e.path = string(b[at : at+end])
			at += end
			at = start + (at-start)/8*8 + 8 // 1 to 8 NULs, to a multiple of 8
		}
		prev = e.path
		out = append(out, e)
	}
	// A split index keeps entries in another file.
	for at+8 <= len(b)-20 {
		if string(b[at:at+4]) == "link" || string(b[at:at+4]) == "sdir" {
			return nil, errors.New("a split or sparse index")
		}
		at += 8 + int(binary.BigEndian.Uint32(b[at+4:]))
	}
	return out, nil
}
