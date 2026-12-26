package server

import (
	"context"
	"hash/fnv"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// withholdIndexedExport leaves the index as it is for a package whose export
// data could not be written.
func withholdIndexedExport(t *testing.T, s *Server, pkgPath string) {
	t.Helper()
	ctx := context.Background()
	idx := s.idx.Load()
	p, err := idx.db.GetUnit(ctx, store.Hash(pkgPath))
	if err != nil {
		t.Fatalf("GetUnit(%s): %v", pkgPath, err)
	}
	blob, ok, err := idx.cas.Get(ctx, p.BlobKey)
	if err != nil || !ok {
		t.Fatalf("CAS.Get(%s) = %v, %v", pkgPath, ok, err)
	}
	u, err := store.DecodeUnitBlob(blob)
	if err != nil {
		t.Fatalf("DecodeUnitBlob(%s): %v", pkgPath, err)
	}
	u.Export = nil
	if err := idx.cas.Put(p.BlobKey, store.EncodeUnitBlob(&u)); err != nil {
		t.Fatalf("CAS.Put(%s): %v", pkgPath, err)
	}

	// The record says so too, with the hash of no bytes, and what refers to the
	// package is built as by a run that withheld it.
	withheld := p
	withheld.ExportHash = fnv.New64a().Sum64()
	replacement := []store.UnitPointerReplacement{{PkgHash: store.Hash(pkgPath), Old: p, New: withheld}}
	if n, err := idx.db.ReplaceUnitPointers(replacement); err != nil || n != 1 {
		t.Fatalf("ReplaceUnitPointers(%s) = %d, %v", pkgPath, n, err)
	}
	ws := s.workspace()
	opts := withSharedDepCAS(t, &index.Options{RelativePaths: RelativeIndexPaths(ws.root)})
	if _, err := index.ReindexPackages(ctx, ws.snap, idx.db, idx.cas, []string{pkgPath}, os.ReadFile, opts); err != nil {
		t.Fatalf("ReindexPackages(%s): %v", pkgPath, err)
	}
}

// A package referring to one without export data, directly or through another,
// has to be checked from source with it, or their types differ; a dependency
// analyzed for its facts has to be checked against the source too.
func TestAnalysis_DependencyImportingAPackageWithWithheldExport(t *testing.T) {
	const pkgA, pkgC, pkgD = "example.com/m/a", "example.com/m/c", "example.com/m/d"
	const wrapper = "package a\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/m/c\"\n)\n\nfunc Logf(_ c.T, format string, args ...any) { fmt.Printf(format, args...) }\n\ntype U struct{}\n\nfunc Take(U) {}\n"
	// d's export data names a, for U, and not c.
	const user = "package d\n\nimport \"example.com/m/a\"\n\nfunc Get() a.U { return a.U{} }\n"
	const src = "package m\n\nimport (\n\t\"example.com/m/a\"\n\t\"example.com/m/c\"\n\t\"example.com/m/d\"\n)\n\nfunc F() {\n\ta.Logf(c.T{}, \"%d\", \"x\")\n\ta.Take(d.Get())\n}\n"

	s, log, root := newAnalysisServer(t, map[string]string{"b.go": src, "a/a.go": wrapper, "c/c.go": "package c\n\ntype T struct{}\n", "d/d.go": user})
	// Facts an earlier run stored for the same sources would hide how a is
	// checked.
	s.depExportCAS = nil
	withholdIndexedExport(t, s, pkgC)

	ws := s.workspace()
	indexed := newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(ws.root))
	if data, ok := indexed.blob(context.Background(), pkgC); ok {
		t.Errorf("blob(%s) = %d bytes, true, want none for a withheld export", pkgC, len(data))
	}
	// The index still serves a, which refers to c's types, and d.
	for _, pkgPath := range []string{pkgA, pkgD} {
		if _, ok := indexed.blob(context.Background(), pkgPath); !ok {
			t.Errorf("blob(%s) = false, want its export data", pkgPath)
		}
	}

	file := filepath.Join(root, "b.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "with the finding of a's print wrapper", hasSources("printf"))
}
