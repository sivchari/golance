package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Requests about a document wait for its didOpen to return, so didOpen must
// not wait for the package to be compared with the index. The comparison here
// is held at the point where it records that the package is out of date.
func TestHandleDidOpen_ReturnsBeforeTheIndexIsCompared(t *testing.T) {
	dir := t.TempDir()
	writeModuleFile(t, dir, "go.mod", "module example.com/openwait\n\ngo 1.23\n")
	writeModuleFile(t, dir, "a/a.go", "package a\n\n// V returns 1.\nfunc V() int { return 1 }\n")
	before, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	idx, _ := newIndex(t, before, dir)

	const src = "package b\n\n// W returns 2.\nfunc W() int { return 2 }\n"
	file := writeModuleFile(t, dir, "b/b.go", src)
	snap, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	idx.resolver = xref.New(idx.db, idx.cas, snap, RelativeIndexPaths(dir))
	installIndex(t, s, snap, dir, idx)
	params := mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(file), Version: 1, Text: src},
	})

	s.pending.mu.Lock()
	opened := make(chan error, 1)
	go func() { opened <- s.handleDidOpen(context.Background(), params) }()
	select {
	case err := <-opened:
		s.pending.mu.Unlock()
		if err != nil {
			t.Fatalf("handleDidOpen: %v", err)
		}
	case <-time.After(30 * time.Second):
		s.pending.mu.Unlock()
		<-opened
		t.Fatal("handleDidOpen waited for the comparison with the index")
	}

	// The comparison still runs, and repairs what it finds.
	deadline := time.Now().Add(reindexWait)
	for {
		_, err := idx.db.GetUnit(context.Background(), store.Hash("example.com/openwait/b"))
		if err == nil && !s.pending.current().has("example.com/openwait/b") {
			break
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetUnit(b): %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("b was not reindexed after didOpen: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.reindexWG.Wait()
}
