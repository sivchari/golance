// Package diff computes the byte-range edits needed to turn one text into
// another, and where its lines went, using Myers' shortest-edit-script
// algorithm (E. Myers, "An O(ND) Difference Algorithm and Its Variations",
// 1986) — the same algorithm gopls's own internal/diff package uses for
// textDocument/formatting (gopls@v0.23.0's internal/golang/format.go,
// computeTextEdits -> internal/diff.Strings -> internal/diff/lcs). That
// package is unimportable here (golang.org/x/tools/internal/diff/lcs is
// internal to the golang.org/x/tools module, and golance is a separate
// module), so this reimplements the algorithm at line granularity — a
// clean line-level diff, rather than gopls's finer rune-level one, which
// is sufficient for gofmt/goimports output (every change gofmt/goimports
// makes replaces whole lines) and already matches what an editor expects
// from a minimal formatting edit.
package diff

import (
	"math"
	"slices"
	"strings"
)

// Edit describes replacing the half-open byte range [Start, End) of the
// "before" text passed to Lines with New. Start and End always fall on a
// line boundary in "before" — the start of a line or the end of the file.
type Edit struct {
	Start, End int
	New        string
}

// Lines returns the edits needed to turn before into after, computed at
// line granularity (each line carries its own trailing '\n', so every
// edit's Start and End land exactly on a line boundary) via Myers'
// shortest-edit-script algorithm. It returns nil if before and after split
// into identical lines.
func Lines(before, after []byte) []Edit {
	a, offsets := splitLines(before)
	b, _ := splitLines(after)
	var edits []Edit
	for _, h := range hunks(a, b) {
		edits = append(edits, Edit{Start: offsets[h.aStart], End: offsets[h.aEnd], New: strings.Join(b[h.bStart:h.bEnd], "")})
	}
	return edits
}

// LineMap returns where the lines of before are in after, both numbered from 1.
// A replaced line is at the same place among what replaces it, and a line with
// no counterpart keeps its number.
func LineMap(before, after []byte) func(line uint32) uint32 {
	a, _ := splitLines(before)
	b, _ := splitLines(after)
	hs := hunks(a, b)
	return func(line uint32) uint32 {
		i, shift := int(line)-1, 0
		for _, h := range hs {
			if i < h.aStart {
				break
			}
			if i < h.aEnd {
				if i-h.aStart >= h.bEnd-h.bStart {
					return line
				}
				shift = h.bStart - h.aStart
				break
			}
			shift = h.bEnd - h.aEnd
		}
		if mapped := i + shift; mapped >= 0 && mapped < len(b) && mapped < math.MaxUint32 {
			return uint32(mapped) + 1
		}
		return line
	}
}

// splitLines splits text into lines, each retaining its own trailing '\n'
// (the final line has none if text does not itself end in one), and
// returns the byte offset at which each line begins. offsets has one more
// entry than lines: offsets[len(lines)] is len(text), letting
// editsFromOps address "the very end of the file" the same way it
// addresses any other line boundary.
func splitLines(text []byte) (lines []string, offsets []int) {
	offsets = append(offsets, 0)
	start := 0
	for i, b := range text {
		if b == '\n' {
			lines = append(lines, string(text[start:i+1]))
			start = i + 1
			offsets = append(offsets, start)
		}
	}
	if start < len(text) {
		lines = append(lines, string(text[start:]))
		offsets = append(offsets, len(text))
	}
	return lines, offsets
}

// opKind categorizes one step of a shortest edit script.
type opKind int

const (
	opEqual opKind = iota
	opDelete
	opInsert
)

// maxScript bounds the lines a script may delete and insert. Myers' memory grows
// with that number, so past it what lies between the equal ends is replaced as
// one.
const maxScript = 2000

// hunk is a run of lines of before, [aStart, aEnd), and those of after,
// [bStart, bEnd), replacing it.
type hunk struct{ aStart, aEnd, bStart, bEnd int }

// hunks returns where b differs from a, in order.
func hunks(a, b []string) []hunk {
	// Two states of a file are mostly equal at both ends, which takes no search.
	head := 0
	for head < min(len(a), len(b)) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < min(len(a), len(b))-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	a, b = a[head:len(a)-tail], b[head:len(b)-tail]
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	trace, offset, ok := shortestEditTrace(a, b)
	if !ok {
		return []hunk{{head, head + len(a), head, head + len(b)}}
	}
	var hs []hunk
	x, y, open := head, head, false
	for _, kind := range backtrack(len(a), len(b), trace, offset) {
		if kind == opEqual {
			x, y, open = x+1, y+1, false
			continue
		}
		if !open {
			hs, open = append(hs, hunk{x, x, y, y}), true
		}
		if kind == opDelete {
			x++
		} else {
			y++
		}
		hs[len(hs)-1].aEnd, hs[len(hs)-1].bEnd = x, y
	}
	return hs
}

// shortestEditTrace runs Myers' greedy O(ND) algorithm and returns the
// sequence of V-array snapshots backtrack needs to reconstruct the
// shortest edit script: trace[d] is V as it stood immediately before d's
// own diagonals were computed. offset centers each V array so k (which
// ranges over [-d, d]) maps to index offset+k, avoiding negative slice
// indices. ok is false for a script longer than maxScript.
func shortestEditTrace(a, b []string) (trace [][]int, offset int, ok bool) {
	n, m := len(a), len(b)
	maxD := min(n+m, maxScript)
	offset = maxD
	v := make([]int, 2*maxD+1)
	for d := 0; d <= maxD; d++ {
		trace = append(trace, append([]int(nil), v...))
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				return trace, offset, true
			}
		}
	}
	return nil, 0, false
}

// backtrack walks trace from the end (a and b both fully consumed) back to
// the start, recovering the shortest edit script in reverse, then reverses
// it into document order.
func backtrack(n, m int, trace [][]int, offset int) []opKind {
	x, y := n, m
	var ops []opKind
	for d := len(trace) - 1; d >= 0; d-- {
		v := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := v[offset+prevK]
		prevY := prevX - prevK

		for x > prevX && y > prevY {
			ops = append(ops, opEqual)
			x--
			y--
		}
		if d > 0 {
			if x == prevX {
				ops = append(ops, opInsert)
			} else {
				ops = append(ops, opDelete)
			}
			x, y = prevX, prevY
		}
	}
	slices.Reverse(ops)
	return ops
}
