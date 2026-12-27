package server

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rpc"
)

// endConnection has s's connection served and over, after which nothing more
// starts in the background.
func endConnection(t *testing.T, s *Server) {
	t.Helper()
	if err := s.rpc.Serve(t.Context(), strings.NewReader(""), io.Discard); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// endedServer returns a Server whose connection is over.
func endedServer(t *testing.T) *Server {
	t.Helper()
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	endConnection(t, s)
	return s
}

// An initialize still being handled when the input ends must not leave the
// requests behind it waiting for a load that never starts.
func TestHandleInitialize_AfterSessionEndReleasesWorkspaceWaiters(t *testing.T) {
	s := endedServer(t)
	root := t.TempDir()
	params := mustMarshal(t, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: uri.File(root), Name: "root"}}),
		},
	})
	if _, err := s.handleInitialize(t.Context(), params); err != nil {
		t.Fatalf("handleInitialize: %v", err)
	}

	if s.lacking(needWorkspace, new(arrival)) != nil {
		t.Error("those waiting for the workspace are not released")
	}
}

func TestSpawn_AfterSessionEndLeavesNothingToWaitFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := endedServer(t)
		// A session with a lifetime of its own, which its release waits out.
		s.ctx, s.cancel = context.WithCancel(context.Background())
		defer s.cancel()
		s.spawn(func(context.Context) { t.Error("spawn ran work after the connection was over") })

		waited := make(chan struct{})
		go func() {
			s.bg.Wait()
			close(waited)
		}()
		synctest.Wait()
		select {
		case <-waited:
		default:
			s.bg.Done() // lets the bubble end
			t.Error("a release would wait forever for work that never started")
		}
	})
}

func TestRestartFailedLoad_AfterSessionEndIsNotLeftRetrying(t *testing.T) {
	s := endedServer(t)
	s.status.failLoad(&workspaceLoadError{root: t.TempDir(), err: errIntentionalTestGraphLoadFailure})
	s.restartFailedLoad()
	if s.wsLoadRetrying.Load() {
		t.Error("a retry that never started is recorded as under way")
	}
}

func TestStdPackageOf_AfterSessionEndReleasesItsWaiters(t *testing.T) {
	s := endedServer(t)
	index := &stdIndex{src: t.TempDir(), done: make(chan struct{}), packages: map[string]*stdPackage{}}
	pkg, _ := s.stdPackageOf(t.Context(), index, "fmt", time.Now())

	select {
	case <-pkg.done:
	default:
		t.Error("a package that will never be read is still waited for")
	}
}

func TestStdReading_AfterSessionEndReleasesItsWaiters(t *testing.T) {
	s, _ := newTestServerNoIndex(t)
	endConnection(t, s)
	index, started := s.stdReading(s.workspace())
	if !started {
		t.Fatal("the reading was already there")
	}

	select {
	case <-index.done:
	default:
		t.Error("a standard library that will never be read is still waited for")
	}
}

func TestScheduleClosedRecheck_AfterSessionEndIsNotLeftWaiting(t *testing.T) {
	// The bubble's clock fires the timer without waiting for it.
	synctest.Test(t, func(t *testing.T) {
		s := endedServer(t)
		s.closedRecheck.delay = time.Second
		s.scheduleClosedRecheck()
		time.Sleep(time.Second)
		synctest.Wait()

		if !s.closedRecheck.idle() {
			t.Error("a recheck that never started is still waited for")
		}
	})
}

func TestStop_EndsClosedRecheck(t *testing.T) {
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.closedRecheck.delay = time.Hour
	s.scheduleClosedRecheck()
	s.Stop()
	if !s.closedRecheck.idle() {
		t.Error("the recheck waiting at Stop is still to run")
	}

	s.scheduleClosedRecheck()
	if !s.closedRecheck.idle() {
		t.Error("a recheck was scheduled after Stop")
	}
}

// A timer that fired just before Stop runs its function after it, when Stop
// no longer waits for it.
func TestWatchDebouncerStop_FiredTimerRunsNothing(t *testing.T) {
	ran := false
	w := newWatchDebouncer(time.Hour, func(string, bool) { ran = true })
	w.onEvent("root", false)
	w.Stop()
	w.fire()
	if ran {
		t.Error("a pass ran after Stop returned")
	}
}
