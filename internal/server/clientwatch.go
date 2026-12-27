package server

import (
	"context"
	"os"
	"time"
)

// defaultClientWatchInterval is how often watchClientProcess polls whether
// initialize's processId is still alive.
const defaultClientWatchInterval = 10 * time.Second

// clientWatchInterval is defaultClientWatchInterval, overridable via
// GOLANCE_CLIENT_WATCH_INTERVAL (a time.Duration string, e.g. "1s"). Only
// the e2e suite (TestE2E_ServerExitsWhenClientProcessDies) needs a faster
// tick, to observe a real client-death shutdown without waiting out a real
// 10 second poll.
var clientWatchInterval = clientWatchIntervalFromEnv()

func clientWatchIntervalFromEnv() time.Duration {
	if v := os.Getenv("GOLANCE_CLIENT_WATCH_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return defaultClientWatchInterval
}

// watchProcess is openProcessWatch, indirected like lifecycle.go's graphLoad
// so tests can substitute a fake without spawning and killing a real process
// for every case.
var watchProcess = openProcessWatch

// watchClientProcess polls whether pid — the parent process that started
// this session, per initialize's processId — is still alive, calling
// s.opts.ClientGone (if set) at most once and returning as soon as it finds
// pid gone. Returns without ever calling ClientGone if ctx is done first
// (the session ended on its own, e.g. a normal "exit").
//
// This exists because a dead editor does not guarantee stdin's write end
// ever closes: a surviving child process that inherited the pipe's write
// end keeps it open, so Serve's read loop blocks on readFrame forever
// instead of observing EOF, leaving this session running as an orphan that
// keeps holding the shared facts index's exclusive lock (see
// internal/store's package doc) for every other session on this root. The
// LSP spec requires exactly this behavior for initialize's processId.
func (s *Server) watchClientProcess(ctx context.Context, pid int) {
	alive, release := watchProcess(pid)
	defer release()
	ticker := time.NewTicker(clientWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !alive() {
			s.logger.Printf("golance: client process %d is gone; shutting down", pid)
			if s.opts.ClientGone != nil {
				s.opts.ClientGone()
			}
			return
		}
	}
}
