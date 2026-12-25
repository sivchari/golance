package server

import (
	"context"
	"go/types"
	"os"
	"path/filepath"
	"testing"
)

// Deciding whether a decoded package has to be checked from source reads no
// unit record: every recheck asks it of every package it decodes.
func TestRootExportSource_RefersToWithheld_ReadsNoUnit(t *testing.T) {
	const pkgB, pkgC = "example.com/rootexport/b", "example.com/rootexport/c"
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", "rootexport"))); err != nil {
		t.Fatalf("copy testdata: %v", err)
	}
	s, _ := newRootExportTestServerAt(t, root)
	ws := s.workspace()
	r := newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(root))
	// What was decoded names b, which imports c.
	decoded := types.NewPackage("example.com/rootexport/a", "a")
	decoded.SetImports([]*types.Package{types.NewPackage(pkgB, "b")})

	db := s.idx.Load().db
	ask := func(want bool) {
		t.Helper()
		before := db.UnitReads()
		if got := r.refersToWithheld(context.Background(), decoded); got != want {
			t.Errorf("refersToWithheld() = %v, want %v", got, want)
		}
		if reads := db.UnitReads() - before; reads != 0 {
			t.Errorf("refersToWithheld() read %d units, want none", reads)
		}
	}
	ask(false)
	withholdIndexedExport(t, s, pkgC)
	ask(true)
}
