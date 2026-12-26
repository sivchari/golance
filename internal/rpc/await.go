package rpc

import (
	"context"
	"sync"
)

type slotKey struct{}

// slot is a running request's claim on a worker of a bounded pool.
type slot struct {
	sem chan struct{}

	mu   sync.Mutex
	held bool // the worker is taken
	done bool // the request has been handled
}

// Await calls wait, which must do nothing but wait, with the worker of ctx's
// request free to run another, and takes a worker again before it returns.
//
// Once ctx is done it no longer waits for a worker, so that a canceled request
// ends however busy its pool is. If ctx does not belong to a request on a
// bounded pool, Await only calls wait.
//
// The caller must hold nothing another request may block on: taking a worker
// again may wait for such requests to end.
func Await(ctx context.Context, wait func()) {
	s, ok := ctx.Value(slotKey{}).(*slot)
	if !ok || !s.giveBack() {
		wait()
		return
	}
	defer s.takeBack(ctx)
	wait()
}

// giveBack frees the worker, reporting false if the request has none.
func (s *slot) giveBack() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		return false
	}
	s.held = false
	<-s.sem // never blocks: the request's own token is in it
	return true
}

// takeBack takes a worker again unless ctx is done first.
func (s *slot) takeBack(ctx context.Context) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		<-s.sem
		return
	}
	s.held = true
}

// end frees the worker, if the request still has one.
func (s *slot) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	if s.held {
		s.held = false
		<-s.sem
	}
}
