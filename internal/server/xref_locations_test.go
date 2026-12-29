package server

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/xref"
)

// noTrailingNewlineText exercises a last line that ends exactly at EOF with
// no trailing newline byte, a boundary buildLineStarts/offsetForLineCol
// must handle the same way byteOffsetForLineCol already does.
const noTrailingNewlineText = "package main\n\nfunc main() {}"

// equivalenceFixtures cover ASCII, UTF-8, and file boundaries.
var equivalenceFixtures = map[string]string{
	"ascii":               asciiText,
	"japanese":            jpText,
	"emoji":               emojiText,
	"no trailing newline": noTrailingNewlineText,
	"empty":               "",
}

// sweepBound converts a fixture length into the sweep's inclusive upper
// bound, two past the last valid value so each sweep also covers the
// out-of-range side. The bound check is the in-range edge gosec's G115
// needs to see for the int -> uint32 narrowing.
func sweepBound(t *testing.T, n int) uint32 {
	t.Helper()
	bound := n + 2
	if bound >= 2 && bound <= math.MaxUint32 {
		return uint32(bound)
	}
	t.Fatalf("fixture length %d out of sweep range", n)
	return 0
}

func TestSourceRange_MatchesOracle(t *testing.T) {
	for name, text := range equivalenceFixtures {
		t.Run(name, func(t *testing.T) {
			b := []byte(text)
			conv := overlay.NewUTF16PositionConverter(b)
			maxLine := sweepBound(t, strings.Count(text, "\n")+1)
			maxCol := sweepBound(t, len(b))
			for line := uint32(0); line <= maxLine; line++ {
				for col := uint32(0); col <= maxCol; col++ {
					for endCol := col; endCol <= maxCol; endCol++ {
						wantRange, wantOK := xrefRangeToLSP(b, line, col, endCol)
						var wantOffset int
						if wantOK {
							wantOffset, _ = byteOffsetForLineCol(b, line, col)
						}
						gotRange, gotOffset, ok := conv.SourceRange(line, col, endCol)
						if ok != wantOK || (ok && (gotRange != wantRange || gotOffset != wantOffset)) {
							t.Fatalf("SourceRange(%d,%d,%d) = (%+v,%d,%v), want (%+v,%d,%v)",
								line, col, endCol, gotRange, gotOffset, ok, wantRange, wantOffset, wantOK)
						}
					}
				}
			}
		})
	}
}

// TestToLSPLocations_MatchesLSPLocationOracle checks that toLSPLocations'
// per-file cache produces exactly the same result, in the same order, as
// calling the single-shot lspLocation once per location -- across a closed
// disk-only file, an open clean file, an open changed one (read as held), and a
// file that cannot be read at all (its locations must be dropped).
func TestToLSPLocations_MatchesLSPLocationOracle(t *testing.T) {
	dir := t.TempDir()
	s := &Server{connection: &connection{overlay: newTestOverlay()}}

	pathA := writeTempFile(t, dir, "a.go", asciiText) // closed, disk-only

	pathC := writeTempFile(t, dir, "c.go", asciiText)
	openDoc(t, s, pathC, asciiText) // open, clean

	savedB := "package p\n\nfunc A() {}\n\nfunc B() {}\n"
	dirtyB := "package p\n\nfunc A() {}\n\n// new comment\n// another\nfunc B() {}\n"
	pathB := writeTempFile(t, dir, "b.go", savedB)
	openDoc(t, s, pathB, savedB)
	changeDoc(t, s, pathB, 2, dirtyB) // open, dirty: two lines inserted before "func B() {}"

	pathMissing := filepath.Join(dir, "missing.go") // never created, never opened

	locs := []xref.Location{
		{File: pathA, Line: 3, Col: 6, EndCol: 10},      // "main"
		{File: pathB, Line: 7, Col: 1, EndCol: 5},       // "func" of B, only in the buffer
		{File: pathC, Line: 1, Col: 1, EndCol: 8},       // "package"
		{File: pathMissing, Line: 1, Col: 1, EndCol: 2}, // unreadable -> dropped
		{File: pathB, Line: 1, Col: 1, EndCol: 8},       // "package"
		{File: pathA, Line: 99, Col: 1, EndCol: 2},      // out of range -> dropped
		{File: pathC, Line: 3, Col: 6, EndCol: 10},
	}

	var want protocol.LocationSlice
	for _, loc := range locs {
		if pl, ok := s.lspLocation(loc); ok {
			want = append(want, pl)
		}
	}

	got := s.toLSPLocations(context.Background(), locs)
	if len(got) != len(want) {
		t.Fatalf("toLSPLocations returned %d locations, want %d: got=%+v want=%+v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("toLSPLocations[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestToLSPLocations_CanceledContextReturnsNil checks that a ctx already
// canceled before conversion starts makes toLSPLocations return nil
// immediately, rather than converting every location first -- see
// toLSPLocations' doc for why an already-canceled request must not run a
// (potentially large) conversion to completion.
func TestToLSPLocations_CanceledContextReturnsNil(t *testing.T) {
	dir := t.TempDir()
	s := &Server{connection: &connection{overlay: newTestOverlay()}}
	path := writeTempFile(t, dir, "a.go", asciiText)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	locs := []xref.Location{{File: path, Line: 3, Col: 6, EndCol: 10}}
	if got := s.toLSPLocations(ctx, locs); got != nil {
		t.Fatalf("toLSPLocations with a canceled ctx = %+v, want nil", got)
	}
}

// TestToLSPLocations_ManyFilesMatchesOracleAndIsDeterministic exercises
// toLSPLocations' file-partitioned concurrent conversion (see its own doc):
// locations spread across many distinct files must still come back in
// exactly the original input order, matching the sequential
// lspLocation oracle location-for-location, and identically
// across repeated calls despite unordered goroutine completion.
func TestToLSPLocations_ManyFilesMatchesOracleAndIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	s := &Server{connection: &connection{overlay: newTestOverlay()}}

	const numFiles = 50
	var locs []xref.Location
	for i := range numFiles {
		path := writeTempFile(t, dir, fmt.Sprintf("f%03d.go", i), asciiText)
		locs = append(locs,
			xref.Location{File: path, Line: 3, Col: 6, EndCol: 10}, // "main"
			xref.Location{File: path, Line: 1, Col: 1, EndCol: 8},  // "package"
			xref.Location{File: path, Line: 99, Col: 1, EndCol: 2}, // out of range -> dropped
		)
	}

	var want protocol.LocationSlice
	for _, loc := range locs {
		if pl, ok := s.lspLocation(loc); ok {
			want = append(want, pl)
		}
	}

	for run := range 3 {
		got := s.toLSPLocations(context.Background(), locs)
		if len(got) != len(want) {
			t.Fatalf("run %d: toLSPLocations returned %d locations, want %d", run, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("run %d: toLSPLocations[%d] = %+v, want %+v", run, i, got[i], want[i])
			}
		}
	}
}

// TestToLSPLocations_ManyFiles_CanceledContextReturnsNil is
// TestToLSPLocations_CanceledContextReturnsNil's many-files counterpart,
// pinning that cancellation still stops the whole (now file-parallel)
// conversion rather than only the one file a single goroutine happened to
// be working on.
func TestToLSPLocations_ManyFiles_CanceledContextReturnsNil(t *testing.T) {
	dir := t.TempDir()
	s := &Server{connection: &connection{overlay: newTestOverlay()}}

	var locs []xref.Location
	for i := range 20 {
		path := writeTempFile(t, dir, fmt.Sprintf("g%03d.go", i), asciiText)
		locs = append(locs, xref.Location{File: path, Line: 3, Col: 6, EndCol: 10})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if got := s.toLSPLocations(ctx, locs); got != nil {
		t.Fatalf("toLSPLocations with a canceled ctx (many files) = %+v, want nil", got)
	}
}
