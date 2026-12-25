package server

import (
	"context"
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
			write := func(name, content string) string {
				t.Helper()
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
				return path
			}
			write("go.mod", "module example.com/late\n\ngo 1.26\n")
			for name, content := range tt.indexed {
				write(name, content)
			}
			s, idx := newWarmServer(t, root)

			greet := write("greet/greet.go", greetSrc)
			use := write("use/use.go", "package use\n\nimport \"example.com/late/greet\"\n\nfunc Use() { greet.Greet() }\n")
			snap, err := graph.Load(graph.Options{Dir: root}, "./...")
			if err != nil {
				t.Fatalf("graph.Load: %v", err)
			}
			// The repair below may take any time on a loaded machine.
			s.repairWait = time.Minute
			s.indexLag.fallBehind()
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
			type answer struct {
				result any
				err    error
			}
			answered := make(chan answer, 1)
			go func() {
				result, err := s.handleReferences(context.Background(), params)
				answered <- answer{result, err}
			}()

			select {
			case got := <-answered:
				t.Fatalf("answered before the repair: %#v, %v", got.result, got.err)
			case <-time.After(200 * time.Millisecond):
			}
			s.revalidateIndex(context.Background(), root)

			got := <-answered
			if got.err != nil {
				t.Fatalf("handleReferences: %v", got.err)
			}
			locs, ok := got.result.(protocol.LocationSlice)
			if !ok || len(locs) != 1 || locs[0].URI.FsPath() != use {
				t.Fatalf("handleReferences = %#v, want one location in %s", got.result, use)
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

func TestIndexLag(t *testing.T) {
	over := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	var l indexLag
	if l.behind() != nil {
		t.Fatal("a new index lag is behind")
	}
	first := l.fallBehind()
	behind := l.behind()
	second := l.fallBehind()
	l.caughtUp(first)
	if over(behind) {
		t.Error("caught up although something fell behind since")
	}
	l.caughtUp(second)
	if !over(behind) || l.behind() != nil {
		t.Error("still behind after catching up with the latest")
	}

	third := l.fallBehind()
	behind = l.behind()
	l.abandon()
	if !over(behind) {
		t.Error("abandon leaves queries waiting")
	}
	l.caughtUp(third) // must not close again
}

func TestOnceRecorded(t *testing.T) {
	missing := fmt.Errorf("no facts: %w", store.ErrNotFound)
	found := []xref.Location{{File: "x.go"}}

	t.Run("asks again once caught up", func(t *testing.T) {
		s := &Server{}
		n := s.indexLag.fallBehind()
		calls := 0
		locs, err := s.onceRecorded(context.Background(), func() ([]xref.Location, error) {
			calls++
			if calls > 1 {
				return found, nil
			}
			s.indexLag.caughtUp(n) // while the query runs
			return nil, missing
		})
		if err != nil || len(locs) != 1 || calls != 2 {
			t.Errorf("onceRecorded = %v, %v after %d calls, want the second answer", locs, err, calls)
		}
	})

	t.Run("gives the error when the index is not behind", func(t *testing.T) {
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
		s.indexLag.fallBehind()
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
		s.indexLag.fallBehind()
		calls := 0
		_, err := s.onceRecorded(context.Background(), func() ([]xref.Location, error) {
			calls++
			if calls == 1 {
				s.indexLag.abandon()
			}
			return nil, missing
		})
		if !errors.Is(err, store.ErrNotFound) || calls != 2 {
			t.Errorf("onceRecorded error = %v after %d calls, want the query's own after 2", err, calls)
		}
	})
}
