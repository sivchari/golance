package server

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// A check asking whether the index is there while one is being opened gets
// the answer once it is installed, not "no".
func TestWarmOpen_ChecksWaitForTheIndexBeingOpened(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, goModName, "module example.com/warm\n\ngo 1.26\n")
	writeTempFile(t, dir, "a.go", "package warm\n")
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
	indexReady := s.workspace().depCache.indexReady

	synctest.Test(t, func(t *testing.T) {
		s.warmOpen.begin()
		answered, ready := false, false
		go func() {
			ready = indexReady()
			answered = true
		}()
		synctest.Wait()
		if answered {
			t.Fatal("indexReady answered while the warm open was pending")
		}
		s.installWarmIndex(&indexState{})
		synctest.Wait()
		if !answered || !ready {
			t.Fatalf("after the index was installed: answered=%v ready=%v, want both", answered, ready)
		}
	})
}

func TestWarmOpenGate_ReleaseAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g warmOpenGate
		if err := g.wait(t.Context()); err != nil { // nothing pending
			t.Fatalf("wait: %v", err)
		}

		g.begin()
		start := time.Now()
		g.releaseAfter(time.Second)
		_ = g.wait(t.Context())
		if waited := time.Since(start); waited != time.Second {
			t.Fatalf("waited %v, want %v", waited, time.Second)
		}
		g.release() // the open ending later is harmless

		g.begin()
		stop := g.releaseAfter(time.Second)
		stop()
		released := false
		go func() {
			_ = g.wait(t.Context())
			released = true
		}()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if released {
			t.Fatal("gate released by a stopped timer")
		}
		g.release()
	})
}

// An index locked by another session does not hold queries back until the
// wait for its lock is over.
func TestTryWarmOpen_LockedIndexReleasesWaitingQueries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	holder, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := holder.Close(); err != nil {
			t.Errorf("close holder: %v", err)
		}
	})

	s.warmOpen.begin()
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		if idx, ok := s.tryWarmOpen(root); ok {
			if err := idx.db.Close(); err != nil {
				t.Errorf("db.Close: %v", err)
			}
		}
	}()
	// Let tryWarmOpen get to the lock it cannot take before asking.
	_ = s.warmOpen.wait(t.Context())
	select {
	case <-opened:
		t.Error("queries were held until the open of a locked index was over")
	default:
	}
	<-opened
}
