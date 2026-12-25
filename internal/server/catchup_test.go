package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// A package written since the index was built is listed by a reloaded
// workspace before the repair has recorded it; references wait for that.
func TestHandleReferences_WaitsForThePackageBeingRecorded(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	write := func(name, content string) string {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	load := func() *graph.Snapshot {
		snap, err := graph.Load(graph.Options{Dir: root}, "./...")
		if err != nil {
			t.Fatalf("graph.Load: %v", err)
		}
		return snap
	}

	write("go.mod", "module example.com/late\n\ngo 1.26\n")
	write("a/a.go", "package a\n")
	snap := load()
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

	greet := write("greet/greet.go", "package greet\n\nfunc Greet() {}\n")
	use := write("use/use.go", "package use\n\nimport \"example.com/late/greet\"\n\nfunc Use() { greet.Greet() }\n")
	end := s.catchUp.begin()
	s.installSnapshot(root, load())

	params := mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(greet)},
			Position:     protocol.Position{Line: 2, Character: 5},
		},
	})
	type answer struct {
		result any
		err    error
	}
	answered := make(chan answer, 1)
	go func(params json.RawMessage) {
		result, err := s.handleReferences(context.Background(), params)
		answered <- answer{result, err}
	}(params)

	select {
	case got := <-answered:
		t.Fatalf("answered before the package was recorded: %#v, %v", got.result, got.err)
	case <-time.After(200 * time.Millisecond):
	}
	s.revalidateIndex(context.Background(), root)
	end()

	got := <-answered
	if got.err != nil {
		t.Fatalf("handleReferences: %v", got.err)
	}
	locs, ok := got.result.(protocol.LocationSlice)
	if !ok || len(locs) != 1 || locs[0].URI.FsPath() != use {
		t.Fatalf("handleReferences = %#v, want one location in %s", got.result, use)
	}
}

func TestOnceRecorded(t *testing.T) {
	missing := fmt.Errorf("no facts: %w", store.ErrNotFound)
	found := []xref.Location{{File: "x.go"}}

	t.Run("asks again after the pass under way", func(t *testing.T) {
		s := &Server{}
		end := s.catchUp.begin()
		calls := 0
		locs, err := s.onceRecorded(context.Background(), func() ([]xref.Location, error) {
			if calls++; calls > 1 {
				return found, nil
			}
			end() // the pass ends while the query runs
			return nil, missing
		})
		if err != nil || len(locs) != 1 || calls != 2 {
			t.Errorf("onceRecorded = %v, %v after %d calls, want the second answer", locs, err, calls)
		}
	})

	t.Run("gives the error when nothing is being recorded", func(t *testing.T) {
		s := &Server{}
		calls := 0
		_, err := s.onceRecorded(context.Background(), func() ([]xref.Location, error) {
			calls++
			return nil, missing
		})
		if !errors.Is(err, store.ErrNotFound) || calls != 1 {
			t.Errorf("onceRecorded error = %v after %d calls, want the query's own once", err, calls)
		}
	})

	t.Run("stops waiting with the request", func(t *testing.T) {
		s := &Server{}
		defer s.catchUp.begin()()
		ctx, cancel := context.WithCancel(context.Background())
		_, err := s.onceRecorded(ctx, func() ([]xref.Location, error) {
			cancel()
			return nil, missing
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("onceRecorded error = %v, want context.Canceled", err)
		}
	})

	t.Run("does not wait for a rebuild", func(t *testing.T) {
		s := &Server{}
		defer s.catchUp.begin()()
		calls := 0
		_, err := s.onceRecorded(context.Background(), func() ([]xref.Location, error) {
			if calls++; calls == 1 {
				s.catchUp.abandon()
			}
			return nil, missing
		})
		if !errors.Is(err, store.ErrNotFound) || calls != 2 {
			t.Errorf("onceRecorded error = %v after %d calls, want the query's own after 2", err, calls)
		}
	})
}
