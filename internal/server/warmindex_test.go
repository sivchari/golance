package server

import (
	"context"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// goModName is the module file temporary fixtures write.
const goModName = "go.mod"

// A file checked before the warm index is installed sees the cold-build gate;
// installing the index must recheck it, or that result stays until an edit.
func TestInstallWarmIndex_RechecksFilesCheckedBeforeTheIndexOpened(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, goModName, "module example.com/warm\n\ngo 1.26\n")
	const src = "package warm\n\nimport \"errors\"\n\n// Err is a fixture value.\nvar Err = errors.New(\"x\")\n"
	file := writeTempFile(t, dir, "a.go", src)
	snap, err := graph.Load(graph.Options{Dir: dir, Offline: true}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.depExportCAS = cas // isolated from the machine-global cache
	s.setWorkspace(dir, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	openDoc(t, s, file, src)

	// Checked before the index is installed: the cold-build gate leaves the
	// not-yet-persisted import unresolved, and the engine caches that result.
	gated, err := s.workspace().engine.Get(context.Background(), file)
	if err != nil {
		t.Fatalf("Get before the index opened: %v", err)
	}
	if len(gated.Package().Imports()) != 0 && gated.Package().Imports()[0].Complete() {
		t.Fatal("import resolved before the index opened; the fixture no longer exercises the gate")
	}

	s.installWarmIndex(&indexState{})

	cp, err := s.workspace().engine.Get(context.Background(), file)
	if err != nil {
		t.Fatalf("Get after the index opened: %v", err)
	}
	obj := cp.Package().Scope().Lookup("Err")
	if obj == nil || obj.Type().String() != "error" {
		t.Fatalf("Err = %v after the index opened, want a variable of type error", obj)
	}
}
