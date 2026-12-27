package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sivchari/golance/internal/proctree"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/server"
)

// exitTimeout bounds each of the two waits between the end of a session and
// the process's exit: for handlers and background work, and for the server to
// release what it holds. What has not finished by then is abandoned; every
// cache is written so that a write cut short is never read.
const exitTimeout = 500 * time.Millisecond

// forceExitTimeout bounds how long the process lives after its client is gone
// or it was signaled to end, for a stdin that takes no read deadline or a
// teardown that hangs despite exitTimeout.
const forceExitTimeout = 3 * time.Second

// serveLSP serves LSP over stdin and stdout until the client disconnects,
// sends "exit" or is found gone, or the process is signaled to end, and
// returns the error that ended the session. Nothing golance started is left
// running when it returns.
func serveLSP(logger *log.Logger, stdin io.Reader, stdout io.Writer, opts *server.Options) error {
	var forced atomic.Pointer[time.Timer]
	defer func() {
		if t := forced.Load(); t != nil {
			t.Stop()
		}
	}()
	// endInput fails Serve's read of stdin, which ends the session through its
	// normal teardown, instead of killing the process under its handlers.
	endInput := func(why string) {
		if f, ok := stdin.(*os.File); ok {
			_ = f.SetReadDeadline(time.Now())
		}
		t := time.AfterFunc(forceExitTimeout, func() {
			logger.Printf("golance: %s and shutdown did not complete in %s; forcing exit", why, forceExitTimeout)
			proctree.KillDescendants()
			os.Exit(1)
		})
		if !forced.CompareAndSwap(nil, t) {
			t.Stop()
		}
	}

	rpcServer := rpc.NewServer(
		rpc.WithLogger(logger),
		rpc.WithDrainTimeout(exitTimeout),
		// Stopped before their contexts are canceled: that kills each go
		// command alone, and what it started could no longer be found.
		rpc.WithSessionEnd(func() func() { return proctree.Freeze(os.Getpid()).Kill }),
	)
	opts.ClientGone = func() { endInput("client is gone") }
	srv := server.New(rpcServer, *opts)

	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	unregister := context.AfterFunc(signals, func() { endInput("golance was signaled") })

	serveErr := rpcServer.Serve(context.Background(), stdin, stdout)
	// Before the deferred stop, which cancels signals as well.
	unregister()
	if !stopWithin(srv.Stop, exitTimeout) {
		logger.Printf("golance: abandoning a shutdown that took over %s", exitTimeout)
	}
	// What was started since the session ended.
	proctree.KillDescendants()
	return serveErr
}

// stopWithin runs stop and reports whether it returned within d.
func stopWithin(stop func(), d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		stop()
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// exitWithParent ends the process, and what it has started, once r, the pipe
// the server holds open, reaches its end.
func exitWithParent(r io.Reader) {
	_, _ = io.Copy(io.Discard, r)
	proctree.KillDescendants()
	os.Exit(1)
}
