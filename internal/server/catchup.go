package server

import (
	"context"
	"errors"
	"sync"

	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// catchUpGate tracks the passes bringing the open facts index up to date with
// the workspace, during which the index lacks packages the workspace lists.
type catchUpGate struct {
	mu     sync.Mutex
	passes int
	done   chan struct{} // nil when there is nothing to wait for
}

// begin announces a pass and returns the function that ends it.
func (g *catchUpGate) begin() (end func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done == nil {
		g.done = make(chan struct{})
	}
	g.passes++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.passes--; g.passes == 0 {
			g.releaseLocked()
		}
	}
}

// abandon lets the waiting queries go: what is under way now is a whole
// rebuild, too long to hold them for.
func (g *catchUpGate) abandon() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releaseLocked()
}

func (g *catchUpGate) releaseLocked() {
	if g.done != nil {
		close(g.done)
		g.done = nil
	}
}

// underWay returns the channel closed when the passes now under way end, or
// nil if there are none.
func (g *catchUpGate) underWay() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.done
}

// onceRecorded runs query again, when the index has caught up, for as long as
// it fails for want of facts that are being recorded. It returns ctx's error
// if ctx ends the wait.
func (s *Server) onceRecorded(ctx context.Context, query func() ([]xref.Location, error)) ([]xref.Location, error) {
	for {
		// Taken first: the pass may end while query runs.
		before := s.catchUp.underWay()
		locs, err := query()
		if !errors.Is(err, store.ErrNotFound) {
			return locs, err
		}
		if before == nil {
			before = s.catchUp.underWay()
		}
		if before == nil {
			return locs, err
		}
		select {
		case <-before:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
