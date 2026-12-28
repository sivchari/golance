package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

func loadHTTPModule(t *testing.T) *graph.Snapshot {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		goModName: "module example.com/httpmod\n\ngo 1.26\n",
		"a.go":    "package httpmod\n\nimport \"net/http\"\n\n// H is a fixture value.\nvar H http.Handler\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: dir, Offline: true}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	return snap
}

func TestEnsureDepProvider_ReadsBlobsTheIndexerWrote(t *testing.T) {
	snap := loadHTTPModule(t)
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}

	// The indexer keys every blob with the snapshot's own build fingerprint
	// (see index.Build).
	meta := depcheck.NewGraphMetadataSource(snap)
	indexer := depexport.NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}),
		depexport.Options{BuildFlagsFingerprint: snap.BuildFingerprint()})
	if _, ok, err := indexer.ExportData("errors"); err != nil || !ok {
		t.Fatalf("ExportData(errors): ok=%v err=%v", ok, err)
	}

	s := &Server{connection: &connection{depExportCAS: cas}}
	exports := s.ensureDepProvider(nil, snap).depExports
	if _, ok, err := exports.ExportDataFromCache("errors"); err != nil || !ok {
		t.Fatalf("server ExportDataFromCache(errors): ok=%v err=%v, want the indexer's blob", ok, err)
	}
}

func TestEnsureDepProvider_StdVendoredImportIsComplete(t *testing.T) {
	snap := loadHTTPModule(t)
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	s := &Server{connection: &connection{depExportCAS: cas}}
	exports := s.ensureDepProvider(nil, snap).depExports

	// net/http imports golang.org/x/... packages that the graph only knows
	// under their GOROOT "vendor/" paths.
	_, complete, ok, err := exports.ExportDataComplete("net/http")
	if err != nil || !ok {
		t.Fatalf("ExportDataComplete(net/http): ok=%v err=%v", ok, err)
	}
	if !complete {
		t.Fatal("ExportDataComplete(net/http): complete = false, want true; a std package must resolve its vendored imports")
	}
}
