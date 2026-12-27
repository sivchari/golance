package server

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"testing"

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
