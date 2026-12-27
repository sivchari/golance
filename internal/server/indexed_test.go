package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// modulePaths returns where writeModule put each of files under root.
func modulePaths(root string, files map[string]string) map[string]string {
	paths := make(map[string]string, len(files))
	for rel := range files {
		paths[rel] = filepath.Join(root, filepath.FromSlash(rel))
	}
	return paths
}

// newIndex builds the index of snap, the module at root, into a database and a
// blob store of its own, and returns it with the blobs' directory.
func newIndex(t *testing.T, snap *graph.Snapshot, root string) (idx *indexState, casDir string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	casDir = filepath.Join(t.TempDir(), "cas")
	cas, err := store.OpenCAS(casDir)
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	relative := RelativeIndexPaths(root)
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: relative})); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	return &indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)}, casDir
}

// installIndex gives s the workspace at root with idx as its index, as a
// finished cold build leaves it. The index's blob store is also s's dependency
// export cache, which every server of the test process would otherwise share.
func installIndex(t *testing.T, s *Server, snap *graph.Snapshot, root string, idx *indexState) {
	t.Helper()
	s.depExportCAS = idx.cas // before setWorkspace, which reads it
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	s.idx.Store(idx)
}

// newIndexedServerAt returns a server over the module in opts.Dir, loaded under
// opts, with its index built.
func newIndexedServerAt(t *testing.T, opts graph.Options) (*Server, *graph.Snapshot) {
	t.Helper()
	snap, err := graph.Load(opts, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	idx, _ := newIndex(t, snap, opts.Dir)
	installIndex(t, s, snap, opts.Dir, idx)
	return s, snap
}
