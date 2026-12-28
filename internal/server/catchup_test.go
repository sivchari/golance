package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

// A query let through once a save has been read is answered with nothing kept
// from before it, here the implementations asked for before the save.
func TestHandleImplementation_KeepsNothingFromBeforeTheSaveWasRead(t *testing.T) {
	s, paths := newIndexedServerOver(t, map[string]string{
		"go.mod":    "module example.com/kept\n\ngo 1.26\n",
		"base/b.go": "package base\n\ntype I interface{ M() }\n",
		"impl/i.go": "package impl\n\ntype T struct{}\n",
	})
	impl, base := paths["impl/i.go"], paths["base/b.go"]
	openFile(t, s, impl)
	openFile(t, s, base)
	at := protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(base)},
		Position:     positionAfter(t, base, "type ", "I"),
	}
	if locs := askImplementation(t, s, at); len(locs) != 0 {
		t.Fatalf("implementations of I = %v, want none", locs)
	}

	s.idxMu.Lock() // the save is not read before the request waits
	saveFile(t, s, impl, "package impl\n\ntype T struct{}\n\nfunc (T) M() {}\n")
	s.analyzers.mu.Lock() // what reads the save stops where analyzers hear of it
	defer s.analyzers.mu.Unlock()
	params := mustMarshal(t, &protocol.ImplementationParams{TextDocumentPositionParams: at})
	answered := newWaitingStart(t)(t.Context(), "implementation before the save is read", func(ctx context.Context) (any, error) {
		return s.handleImplementation(ctx, params)
	})
	s.idxMu.Unlock()

	got := <-answered
	if got.err != nil {
		t.Fatalf("handleImplementation: %v", got.err)
	}
	if locs, ok := got.value.(protocol.LocationSlice); !ok || len(locs) != 1 || locs[0].URI.FsPath() != impl {
		t.Fatalf("handleImplementation = %#v, want T in %s", got.value, impl)
	}
}

// A save can move a call in a package that did not change and has no error, so
// references wait for the save to be read rather than answer from that
// package's record.
func TestHandleReferences_WaitsForTheSaveToBeRead(t *testing.T) {
	s, paths := newIndexedServerOver(t, map[string]string{
		"go.mod":     "module example.com/moved\n\ngo 1.26\n",
		"base/b.go":  "package base\n\ntype A struct{}\n\nfunc (A) M() {}\n\ntype B struct{}\n\nfunc (B) M() {}\n",
		"mid/mid.go": "package mid\n\nimport \"example.com/moved/base\"\n\nfunc New() base.A { return base.A{} }\n",
		"use/use.go": "package use\n\nimport \"example.com/moved/mid\"\n\nfunc F() { mid.New().M() }\n",
	})
	mid, base := paths["mid/mid.go"], paths["base/b.go"]
	openFile(t, s, mid)
	openFile(t, s, base)
	s.idxMu.Lock() // the save is not read before the request waits
	saveFile(t, s, mid, "package mid\n\nimport \"example.com/moved/base\"\n\nfunc New() base.B { return base.B{} }\n")

	params := mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(base)},
			Position:     positionAfter(t, base, "func (B) ", "M"),
		},
	})
	answered := newWaitingStart(t)(t.Context(), "references before the save is read", func(ctx context.Context) (any, error) {
		return s.handleReferences(ctx, params)
	})
	s.idxMu.Unlock()

	got := <-answered
	if got.err != nil {
		t.Fatalf("handleReferences: %v", got.err)
	}
	locs, ok := got.value.(protocol.LocationSlice)
	if !ok || len(locs) != 1 || locs[0].URI.FsPath() != paths["use/use.go"] {
		t.Fatalf("handleReferences = %#v, want one location in %s", got.value, paths["use/use.go"])
	}
}

// A save made while another is being read is read after it, so that what
// imports both is recorded with both as they are now.
func TestHandleReferences_ReadsASaveAfterTheOneUnderWay(t *testing.T) {
	s, paths := newIndexedServerOver(t, map[string]string{
		"go.mod":     "module example.com/turns\n\ngo 1.26\n",
		"base/b.go":  "package base\n\ntype A struct{}\n\nfunc (A) M() {}\n\ntype B struct{}\n\nfunc (B) M() {}\n",
		"mid/mid.go": "package mid\n\nimport \"example.com/turns/base\"\n\nfunc New() base.A { return base.A{} }\n",
		"d/d.go":     "package d\n\nfunc Y() {}\n",
		"use/use.go": "package use\n\nimport (\n\t\"example.com/turns/d\"\n\t\"example.com/turns/mid\"\n)\n\nfunc F() {\n\td.Y()\n\tmid.New().M()\n}\n",
	})
	mid, d, base := paths["mid/mid.go"], paths["d/d.go"], paths["base/b.go"]
	held, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	var once sync.Once
	s.reindexReader = func(path string) ([]byte, error) {
		if path == mid {
			once.Do(func() { // the run of mid stops before it writes anything
				close(held)
				<-release
			})
		}
		return diskReadFile(path)
	}
	openFile(t, s, mid)
	openFile(t, s, d)
	openFile(t, s, base)
	t.Cleanup(letGo)
	saveFile(t, s, mid, "package mid\n\nimport \"example.com/turns/base\"\n\nfunc New() base.B { return base.B{} }\n")
	<-held
	saveFile(t, s, d, "package d\n\nfunc X() {}\n\nfunc Y() {}\n")

	params := mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(base)},
			Position:     positionAfter(t, base, "func (B) ", "M"),
		},
	})
	answered := newWaitingStart(t)(t.Context(), "references before the saves are read", func(ctx context.Context) (any, error) {
		return s.handleReferences(ctx, params)
	})
	letGo()

	got := <-answered
	if got.err != nil {
		t.Fatalf("handleReferences: %v", got.err)
	}
	locs, ok := got.value.(protocol.LocationSlice)
	if !ok || len(locs) != 1 || locs[0].URI.FsPath() != paths["use/use.go"] {
		t.Fatalf("handleReferences = %#v, want one location in %s", got.value, paths["use/use.go"])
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
