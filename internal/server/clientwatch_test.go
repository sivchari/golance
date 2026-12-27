package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

// errIntentionalTestGraphLoadFailure stands in for a real graph.Load
// failure: these tests only care about processId wiring, not about a
// successful workspace load, so failing fast avoids running a real `go
// list` inside a synctest bubble.
var errIntentionalTestGraphLoadFailure = errors.New("intentional test graph load failure")

// fakeClientProcess makes every process watched during the test one that alive
// reports on, and returns how many of the watches have been released.
func fakeClientProcess(t *testing.T, alive func() bool) (released *atomic.Int32) {
	t.Helper()
	released = &atomic.Int32{}
	orig := watchProcess
	watchProcess = func(int) (func() bool, func()) { return alive, func() { released.Add(1) } }
	t.Cleanup(func() { watchProcess = orig })
	return released
}

// TestWatchClientProcess_ClientGoneWhenProcessDies verifies watchClientProcess
// polls the process on clientWatchInterval and calls ClientGone exactly once
// after it starts reporting the client dead — never while it still reports
// alive.
func TestWatchClientProcess_ClientGoneWhenProcessDies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
		s := New(rpcServer, Options{Logger: newTestLogger(t)})

		var alive atomic.Bool
		alive.Store(true)
		fakeClientProcess(t, alive.Load)

		gone := make(chan struct{})
		s.opts.ClientGone = func() { close(gone) }

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go s.watchClientProcess(ctx, 12345)

		time.Sleep(clientWatchInterval)
		synctest.Wait()
		select {
		case <-gone:
			t.Fatal("ClientGone called while the process is still alive")
		default:
		}

		alive.Store(false)
		time.Sleep(clientWatchInterval)
		synctest.Wait()
		select {
		case <-gone:
		default:
			t.Fatal("ClientGone not called after the process was reported dead")
		}
	})
}

// TestWatchClientProcess_StopsOnContextCancel verifies watchClientProcess
// returns once its ctx is canceled (the session ending normally), without
// ever calling ClientGone — a goroutine-leak proof mirroring
// TestGo_TrackedByServeShutdownDrain in internal/rpc.
func TestWatchClientProcess_StopsOnContextCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
		s := New(rpcServer, Options{Logger: newTestLogger(t)})

		released := fakeClientProcess(t, func() bool { return true })

		called := make(chan struct{})
		s.opts.ClientGone = func() { close(called) }

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			s.watchClientProcess(ctx, 1)
			close(done)
		}()

		cancel()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Fatal("watchClientProcess did not return after ctx was canceled")
		}
		if n := released.Load(); n != 1 {
			t.Errorf("released the watch %d times, want 1", n)
		}
		select {
		case <-called:
			t.Fatal("ClientGone called on ctx cancellation, not a process death")
		default:
		}
	})
}

// TestHandleInitialize_NoProcessIDNoWatch verifies handleInitialize starts no
// watchClientProcess goroutine when initialize's processId is absent: even
// with every watched process faked as dead, ClientGone is never called.
func TestHandleInitialize_NoProcessIDNoWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := graphLoad
		graphLoad = func(context.Context, graph.Options, ...string) (*graph.Snapshot, error) {
			return nil, errIntentionalTestGraphLoadFailure
		}
		t.Cleanup(func() { graphLoad = orig })

		fakeClientProcess(t, func() bool { return false })

		rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
		s := New(rpcServer, Options{Logger: newTestLogger(t)})
		called := make(chan struct{})
		s.opts.ClientGone = func() { close(called) }

		root := t.TempDir()
		params := mustMarshal(t, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: uri.File(root), Name: "root"}}),
			},
		})
		if _, err := s.handleInitialize(context.Background(), params); err != nil {
			t.Fatalf("handleInitialize: %v", err)
		}

		time.Sleep(2 * clientWatchInterval)
		synctest.Wait()

		select {
		case <-called:
			t.Fatal("ClientGone called even though initialize had no processId")
		default:
		}
	})
}

// TestHandleInitialize_StartsWatcherForProcessID verifies handleInitialize
// wires processId into a watchClientProcess goroutine (rather than only unit
// testing watchClientProcess in isolation): with the client faked as dead,
// ClientGone fires within one
// clientWatchInterval tick of "initialize" returning.
func TestHandleInitialize_StartsWatcherForProcessID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := graphLoad
		graphLoad = func(context.Context, graph.Options, ...string) (*graph.Snapshot, error) {
			return nil, errIntentionalTestGraphLoadFailure
		}
		t.Cleanup(func() { graphLoad = orig })

		fakeClientProcess(t, func() bool { return false })

		rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
		s := New(rpcServer, Options{Logger: newTestLogger(t)})
		called := make(chan struct{})
		s.opts.ClientGone = func() { close(called) }

		root := t.TempDir()
		pid := int32(99999)
		params := mustMarshal(t, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: uri.File(root), Name: "root"}}),
			},
			ProcessID: &pid,
		})
		if _, err := s.handleInitialize(context.Background(), params); err != nil {
			t.Fatalf("handleInitialize: %v", err)
		}

		time.Sleep(clientWatchInterval)
		synctest.Wait()

		select {
		case <-called:
		default:
			t.Fatal("ClientGone was not called; handleInitialize did not start watchClientProcess for initialize's processId")
		}
	})
}
