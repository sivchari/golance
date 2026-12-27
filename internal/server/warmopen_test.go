package server

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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
		s.status.enter(indexOpening)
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

// holdDBEnv makes the test binary hold the database it names, see holdDB.
const holdDBEnv = "GOLANCE_TEST_HOLD_DB"

// holdDB is another golance process that has the index at path open until its
// standard input closes.
func holdDB(path string) int {
	db, err := store.Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("held")
	_, _ = io.Copy(io.Discard, os.Stdin)
	if err := db.Close(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// holdDBInAnotherProcess has another process hold the database at path for as
// long as the test runs.
func holdDBInAnotherProcess(t *testing.T, path string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), holdDBEnv+"="+path)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the holder: %v", err)
	}
	t.Cleanup(func() {
		if err := stdin.Close(); err != nil {
			t.Errorf("close the holder's stdin: %v", err)
		}
		// The test's context, canceled by now, may have killed it first.
		_ = cmd.Wait()
	})
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
		t.Fatalf("the holder does not hold %s: %q, %v", path, line, err)
	}
}

// An index another process holds does not hold queries back, for however long
// that process keeps it: the session works on a copy of its own.
func TestTryWarmOpen_IndexHeldByAnotherProcess(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	holdDBInAnotherProcess(t, dbPath)

	clone := cloneSharedIndex
	t.Cleanup(func() { cloneSharedIndex = clone })
	cloneSharedIndex = func(src, dst string) error {
		if !returns(func() { _, _, _ = s.view(t.Context(), needOpened) }) {
			t.Error("queries are held while the index is copied")
		}
		return clone(src, dst)
	}

	s.status.enter(indexOpening)
	idx, ok := s.tryWarmOpen(root)
	if !ok {
		t.Fatal("tryWarmOpen() = not ok, want a copy of the held index")
	}
	if err := idx.db.Close(); err != nil {
		t.Errorf("db.Close: %v", err)
	}
	if !s.usePrivateIndex.Load() {
		t.Error("the session does not use an index of its own")
	}
}

// A sweep of the CAS only reads an index, so that one is waited for rather
// than copied, with no query held for it.
func TestTryWarmOpen_IndexBeingReadIsWaitedFor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	reader, err := store.OpenReadOnlyTimeout(dbPath, time.Second)
	if err != nil {
		t.Fatalf("store.OpenReadOnlyTimeout: %v", err)
	}
	closeReader := sync.OnceValue(reader.Close)
	t.Cleanup(func() { _ = closeReader() })

	s.status.enter(indexOpening)
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		idx, ok := s.tryWarmOpen(root)
		if !ok {
			t.Error("tryWarmOpen() = not ok, want the index once it is let go")
			return
		}
		if err := idx.db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	}()
	t.Cleanup(func() { <-opened })
	if !returns(func() { _, _, _ = s.view(t.Context(), needOpened) }) {
		t.Fatal("queries are held for an index being read elsewhere")
	}
	if err := closeReader(); err != nil {
		t.Errorf("close the reader: %v", err)
	}
	<-opened
	if s.usePrivateIndex.Load() {
		t.Error("the session copied an index that was only being read")
	}
}
