package server

import (
	"os"
	"path/filepath"
	"testing"
)

// Deciding what is checked from source for want of export data reads no unit
// record: every recheck asks it of every package it imports.
func TestEngineImporter_Withheld_ReadsNoUnit(t *testing.T) {
	const pkgA, pkgB, pkgC = "example.com/rootexport/a", "example.com/rootexport/b", "example.com/rootexport/c"
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", "rootexport"))); err != nil {
		t.Fatalf("copy testdata: %v", err)
	}
	s, _ := newRootExportTestServerAt(t, root)
	ws := s.workspace()
	ei := &engineImporter{
		unsaved:    s.unsaved,
		depCache:   ws.depCache,
		graphSrc:   ws.graphSrc,
		rootExport: newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(root)),
	}

	db := s.idx.Load().db
	ask := func(want bool) {
		t.Helper()
		before := db.UnitReads()
		routes := ei.sourceRoutes()
		if got := routes != nil; got != want {
			t.Errorf("sourceRoutes() != nil = %v, want %v", got, want)
		}
		// b imports c, and a imports b.
		for _, pkgPath := range []string{pkgA, pkgB, pkgC} {
			if got := routes.covers(pkgPath); got != want {
				t.Errorf("covers(%s) = %v, want %v", pkgPath, got, want)
			}
			if _, unsaved := ei.affected(pkgPath); unsaved {
				t.Errorf("affected(%s) = true with no file open", pkgPath)
			}
		}
		if reads := db.UnitReads() - before; reads != 0 {
			t.Errorf("read %d units, want none", reads)
		}
	}
	ask(false)
	withholdIndexedExport(t, s, pkgC)
	ask(true)
}
