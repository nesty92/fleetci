package testselect

import "strings"

// hunk says a's lines [a, b) became the other text's lines [c, d).
type hunk struct{ a, b, c, d int }

func lines(s string) []string { return strings.Split(s, "\n") }

// maxEdits is the most changed lines diff follows one by one; a file
// changed more is one hunk from its first change to its last.
const maxEdits = 1000

// diff is Myers' shortest edit script from x to y, as hunks in order.
func diff(x, y []string) []hunk {
	pre := 0
	for pre < len(x) && pre < len(y) && x[pre] == y[pre] {
		pre++
	}
	suf := 0
	for suf < len(x)-pre && suf < len(y)-pre && x[len(x)-1-suf] == y[len(y)-1-suf] {
		suf++
	}
	a, b := x[pre:len(x)-suf], y[pre:len(y)-suf]
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	whole := []hunk{{pre, pre + len(a), pre, pre + len(b)}}
	if len(a) == 0 || len(b) == 0 {
		return whole
	}
	// v[k] is how far along a the furthest path on diagonal k gets.
	limit := min(len(a)+len(b), maxEdits)
	v := map[int]int{1: 0}
	var trace []map[int]int
	found := false
	for e := 0; e <= limit && !found; e++ {
		next := make(map[int]int, len(v)+2)
		for k, n := range v {
			next[k] = n
		}
		trace = append(trace, v)
		for k := -e; k <= e; k += 2 {
			i := 0
			if k == -e || k != e && next[k-1] < next[k+1] {
				i = next[k+1]
			} else {
				i = next[k-1] + 1
			}
			j := i - k
			for i < len(a) && j < len(b) && a[i] == b[j] {
				i, j = i+1, j+1
			}
			next[k] = i
			if i >= len(a) && j >= len(b) {
				found = true
				break
			}
		}
		v = next
	}
	if !found {
		return whole
	}
	// Walk back, marking the lines on both sides that stayed.
	i, j := len(a), len(b)
	keepA, keepB := make([]bool, len(a)), make([]bool, len(b))
	for e := len(trace) - 1; e >= 0; e-- {
		p, k := trace[e], i-j
		pk := k - 1
		if k == -e || k != e && p[k-1] < p[k+1] {
			pk = k + 1
		}
		pi := p[pk]
		pj := pi - pk
		for i > max(pi, 0) && j > max(pj, 0) && a[i-1] == b[j-1] {
			i, j = i-1, j-1
			keepA[i], keepB[j] = true, true
		}
		if e > 0 {
			i, j = pi, pj
		}
	}
	var out []hunk
	for i, j = 0, 0; i < len(a) || j < len(b); {
		if i < len(a) && j < len(b) && keepA[i] && keepB[j] {
			i, j = i+1, j+1
			continue
		}
		h := hunk{a: pre + i, c: pre + j}
		for i < len(a) && !keepA[i] {
			i++
		}
		for j < len(b) && !keepB[j] {
			j++
		}
		h.b, h.d = pre+i, pre+j
		out = append(out, h)
	}
	return out
}
