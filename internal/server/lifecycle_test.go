package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// TestHandleInitialize_ReturnsBeforeGraphLoadCompletes verifies the
// structural fix for golance's cold-worktree-open timeout: handleInitialize
// must return InitializeResult immediately, without waiting for the import
// graph load loadWorkspaceAsync runs in the background (see its own doc).
// graphLoad is substituted with a fake that blocks until the test releases
// it, standing in for a slow `go list` against a large monorepo without
// needing an actual synthetic module of that size.
//
// A facts index matching testdata/module is pre-built at the exact
// (HOME-sandboxed) location tryWarmOpen/revalidateIndex resolve for this
// root, so that once graphLoad is unblocked and produces the same
// snapshot, revalidateIndex finds nothing changed and never falls through
// to buildIndex — which would otherwise launch this test binary itself as
// a subprocess (os.Executable() resolves to it under `go test`), the same
// hazard TestRevalidateIndex_UnchangedKeepsWarmOpenHandle guards against.
func TestHandleInitialize_ReturnsBeforeGraphLoadCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		root, err := filepath.Abs(filepath.Join("testdata", "module"))
		if err != nil {
			t.Fatalf("abs testdata root: %v", err)
		}

		snap, err := graph.Load(graph.Options{Dir: root}, "./...")
		if err != nil {
			t.Fatalf("graph.Load: %v", err)
		}
		dbPath := indexDBFile(root)
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
			t.Fatalf("mkdir index dir: %v", err)
		}
		cas, err := store.OpenCAS(casDir(root))
		if err != nil {
			t.Fatalf("store.OpenCAS: %v", err)
		}
		buildTestIndexDB(t, snap, dbPath, cas)

		unblock := make(chan struct{})
		started := make(chan struct{})
		var once sync.Once
		orig := graphLoad
		t.Cleanup(func() { graphLoad = orig })
		graphLoad = func(ctx context.Context, opts graph.Options, patterns ...string) (*graph.Snapshot, error) {
			once.Do(func() { close(started) })
			<-unblock
			return orig(ctx, opts, patterns...)
		}

		s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
		t.Cleanup(func() {
			if idx := s.idx.Load(); idx != nil {
				_ = idx.db.Close()
			}
		})

		params, err := protocol.Marshal(&protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: uri.File(root), Name: "module"}}),
			},
		})
		if err != nil {
			t.Fatalf("marshal InitializeParams: %v", err)
		}

		res, err := s.handleInitialize(context.Background(), params)
		if err != nil {
			t.Fatalf("handleInitialize: %v", err)
		}
		if _, ok := res.(*protocol.InitializeResult); !ok {
			t.Fatalf("handleInitialize result type = %T, want *protocol.InitializeResult", res)
		}
		// The real proof handleInitialize returned before the graph load
		// finished, rather than a wall-clock bound (meaningless under the fake
		// clock): the workspace must still be unset right after it returns.
		if ws := s.workspace(); ws != nil {
			t.Fatal("workspace already populated by the time handleInitialize returned; want it to return before the load completes")
		}

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("loadWorkspaceAsync never called graphLoad")
		}
		if ws := s.workspace(); ws != nil {
			t.Fatal("workspace already populated while graph load is still blocked")
		}

		close(unblock)

		synctest.Wait()
		if s.workspace() == nil {
			t.Fatal("workspace never became ready after graph load was unblocked")
		}
	})
}

// TestHandleInitialized_SetsClientInitialized covers the ordering guarantee
// workspaceReadyRefreshes relies on: s.clientInitialized only becomes true
// once handleInitialized runs, i.e. once the client's own "initialized"
// notification has arrived — never before, since the LSP spec forbids any
// server-initiated request earlier than that.
func TestHandleInitialized_SetsClientInitialized(t *testing.T) {
	s := New(rpc.NewServer(), Options{Logger: newTestLogger(t)})
	if s.clientInitialized.Load() {
		t.Fatalf("clientInitialized = true before handleInitialized ran, want false")
	}
	if err := s.handleInitialized(context.Background(), nil); err != nil {
		t.Fatalf("handleInitialized: %v", err)
	}
	if !s.clientInitialized.Load() {
		t.Fatalf("clientInitialized = false after handleInitialized ran, want true")
	}
}

// A client is asked to refresh only what it declared it can refresh.
func TestClientSupportsRefresh(t *testing.T) {
	trueVal, falseVal := true, false
	for _, kind := range []struct {
		name     string
		supports func(*protocol.InitializeParams) bool
		declare  func(refresh *bool) *protocol.WorkspaceClientCapabilities
	}{
		{"inlayHint", clientSupportsInlayHintRefresh, func(refresh *bool) *protocol.WorkspaceClientCapabilities {
			return &protocol.WorkspaceClientCapabilities{InlayHint: &protocol.InlayHintWorkspaceClientCapabilities{RefreshSupport: refresh}}
		}},
		{"semanticTokens", clientSupportsSemanticTokensRefresh, func(refresh *bool) *protocol.WorkspaceClientCapabilities {
			return &protocol.WorkspaceClientCapabilities{SemanticTokens: &protocol.SemanticTokensWorkspaceClientCapabilities{RefreshSupport: refresh}}
		}},
		{"codeLens", clientSupportsCodeLensRefresh, func(refresh *bool) *protocol.WorkspaceClientCapabilities {
			return &protocol.WorkspaceClientCapabilities{CodeLens: &protocol.CodeLensWorkspaceClientCapabilities{RefreshSupport: refresh}}
		}},
	} {
		for _, tt := range []struct {
			name      string
			workspace *protocol.WorkspaceClientCapabilities
			want      bool
		}{
			{"no workspace capabilities", nil, false},
			{"nothing declared", &protocol.WorkspaceClientCapabilities{}, false},
			{"refreshSupport false", kind.declare(&falseVal), false},
			{"refreshSupport true", kind.declare(&trueVal), true},
		} {
			t.Run(kind.name+"/"+tt.name, func(t *testing.T) {
				params := &protocol.InitializeParams{Capabilities: protocol.ClientCapabilities{Workspace: tt.workspace}}
				if got := kind.supports(params); got != tt.want {
					t.Errorf("supports = %v, want %v", got, tt.want)
				}
			})
		}
	}
}
