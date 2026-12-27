package server

import (
	"testing"

	"github.com/sivchari/golance/internal/faketoolchain"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

func TestTryWarmOpen_AnIndexOfAnotherToolchainIsNotServed(t *testing.T) {
	old, other := faketoolchain.New(t, "go1.99.0"), faketoolchain.New(t, "go1.100.0")
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	populateTempModule(t, root)
	load := func() *graph.Snapshot {
		t.Helper()
		snap, err := graph.Load(graph.Options{Dir: root}, "./...")
		if err != nil {
			t.Fatalf("graph.Load: %v", err)
		}
		return snap
	}

	old.Use(t)
	before := load()
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, before, indexDBFile(root), cas)
	idx, ok := newWorkspaceOnlyServerAt(t, root, before).tryWarmOpen(root)
	if !ok {
		t.Fatal("the index of an unchanged toolchain is not opened")
	}
	if err := idx.db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	other.Use(t)
	after := load()
	if idx, ok := newWorkspaceOnlyServerAt(t, root, after).tryWarmOpen(root); ok {
		t.Error("the index of another toolchain is opened")
		if err := idx.db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	}

	// A toolchain changing under a running session leaves its index behind too.
	s := newWorkspaceOnlyServerAt(t, root, before)
	if !s.installSnapshot(root, after) {
		t.Error("installSnapshot kept the index across a change of toolchain")
	}
}
