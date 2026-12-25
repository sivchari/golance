package server

import (
	"context"
	"path/filepath"
	"testing"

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
}

// A dependency analyzed for its facts has to be checked against a package
// without export data as read from its source, or the facts are lost.
func TestAnalysis_DependencyImportingAPackageWithWithheldExport(t *testing.T) {
	const pkgC = "example.com/m/c"
	const wrapper = "package a\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/m/c\"\n)\n\nfunc Logf(_ c.T, format string, args ...any) { fmt.Printf(format, args...) }\n"
	const src = "package m\n\nimport (\n\t\"example.com/m/a\"\n\t\"example.com/m/c\"\n)\n\nfunc F() { a.Logf(c.T{}, \"%d\", \"x\") }\n"

	s, log, root := newAnalysisServer(t, map[string]string{"b.go": src, "a/a.go": wrapper, "c/c.go": "package c\n\ntype T struct{}\n"})
	// Facts an earlier run stored for the same sources would hide how a is
	// checked.
	s.depExportCAS = nil
	withholdIndexedExport(t, s, pkgC)

	ws := s.workspace()
	indexed := newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(ws.root))
	if data, ok := indexed.blob(context.Background(), pkgC); ok {
		t.Errorf("blob(%s) = %d bytes, true, want none for a withheld export", pkgC, len(data))
	}

	file := filepath.Join(root, "b.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "with the finding of a's print wrapper", hasSources("printf"))
}
