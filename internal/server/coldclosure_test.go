package server

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

// newAnsweringServerNoIndex is newTestServerNoIndex for a Server that answers
// while the index is being built, as the golance binary's does.
func newAnsweringServerNoIndex(t *testing.T) *Server {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.buildingCold.Store(true)
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	awaitServerPersisting(t, s)
	return s
}

// awaitServerPersisting is awaitPersisting for the workspace of s.
func awaitServerPersisting(t *testing.T, s *Server) {
	t.Helper()
	ws := s.workspace()
	awaitPersisting(t, ws.depCache.cold.exports, ws.snap)
}

// awaitPersisting keeps t from removing the CAS of exports while it is still
// being written to. A closure hands out export data before persisting it, and a
// canceled Prefetch returns before; neither gives the test anything to wait on,
// but a new Prefetch returns once every dependency of snap is in the CAS,
// whoever wrote it. It is called after the CAS directory is made, for its
// cleanup to run first.
func awaitPersisting(t *testing.T, exports *depexport.Cache, snap *graph.Snapshot) {
	t.Helper()
	paths := slices.Collect(maps.Keys(snap.Packages))
	t.Cleanup(func() { exports.Prefetch(context.Background(), paths) })
}

// While the index is still being built, an open file is answered for from a
// check of its own import closure, not after the whole workspace is indexed.
func TestHandleHover_DuringIndexBuild_AnswersFromTheFilesOwnClosure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newAnsweringServerNoIndex(t)
	s.indexBuild.begin()
	t.Cleanup(s.indexBuild.release)

	file := filepath.Join(s.workspace().root, "depuse", "depuse.go")
	text, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	openDoc(t, s, file, string(text))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// g.Text in UseGreet, declared in another package of the workspace.
	got, err := s.handleHover(ctx, mustMarshal(t, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     identPositionIn(t, file, text, "Text", 1),
		},
	}))
	if err != nil {
		t.Fatalf("handleHover with the index build under way: %v", err)
	}
	if hover, ok := got.(*protocol.Hover); !ok || hover == nil {
		t.Fatalf("handleHover = %#v, want a hover for Text", got)
	}
	cp, err := s.workspace().engine.Get(ctx, file)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if errs := cp.TypeErrors(); cp.Partial() || len(errs) != 0 {
		t.Errorf("check during the build: partial=%t errors=%v, want a complete one", cp.Partial(), errs)
	}
}
