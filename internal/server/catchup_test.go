package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// A package written since the index was built is listed by a reloaded
// workspace before the repair has recorded it; references wait for that rather
// than leaving its callers out, or failing for want of its facts.
func TestHandleReferences_WaitsForTheRepair(t *testing.T) {
	const greetSrc = "package greet\n\nfunc Greet() {}\n"
	tests := []struct {
		name    string
		indexed map[string]string // there when the index is built
	}{
		{"a caller still to be recorded", map[string]string{"greet/greet.go": greetSrc}},
		{"the declaring package still to be recorded", map[string]string{"a/a.go": "package a\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			writeModuleFile(t, root, "go.mod", "module example.com/late\n\ngo 1.26\n")
			for name, content := range tt.indexed {
				writeModuleFile(t, root, name, content)
			}
			s, idx := newWarmServer(t, root)

			greet := writeModuleFile(t, root, "greet/greet.go", greetSrc)
			use := writeModuleFile(t, root, "use/use.go", "package use\n\nimport \"example.com/late/greet\"\n\nfunc Use() { greet.Greet() }\n")
			snap, err := graph.Load(graph.Options{Dir: root}, "./...")
			if err != nil {
				t.Fatalf("graph.Load: %v", err)
			}
			s.status.ask() // as a graph reload does before it installs
			s.installSnapshot(root, snap)
			if s.idx.Load().db != idx.db {
				t.Fatal("installSnapshot replaced the index")
			}

			params := mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(greet)},
					Position:     protocol.Position{Line: 2, Character: 5},
				},
			})
			answered := newWaitingStart(t)(t.Context(), "references before the repair", func(ctx context.Context) (any, error) {
				return s.handleReferences(ctx, params)
			})
			s.revalidateIndex(context.Background(), root)

			got := <-answered
			if got.err != nil {
				t.Fatalf("handleReferences: %v", got.err)
			}
			locs, ok := got.value.(protocol.LocationSlice)
			if !ok || len(locs) != 1 || locs[0].URI.FsPath() != use {
				t.Fatalf("handleReferences = %#v, want one location in %s", got.value, use)
			}
		})
	}
}

// newWarmServer returns a server over the module in root with its index
// built and open.
func newWarmServer(t *testing.T, root string) (*Server, *indexState) {
	t.Helper()
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)

	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	idx, ok := s.tryWarmOpen(root)
	if !ok {
		t.Fatal("tryWarmOpen() = not ok, want ok")
	}
	s.idx.Store(idx)
	t.Cleanup(func() { _ = idx.db.Close() })
	return s, idx
}
