package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// repairWaitLimit bounds how long a query waits for a repair before answering
// from what the index records so far. A repair takes a fraction of this unless
// it covers much of the workspace.
const repairWaitLimit = 2 * time.Second

// indexLag tracks whether the facts index is behind the workspace: from the
// install of a snapshot, or the start of a revalidation, until a revalidation
// against the latest of them ends.
type indexLag struct {
	mu     sync.Mutex
	latest uint64
	done   chan struct{} // nil while the index is not behind
}

// fallBehind announces a reason for the index to lag and returns its number.
func (l *indexLag) fallBehind() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done == nil {
		l.done = make(chan struct{})
	}
	l.latest++
	return l.latest
}

// caughtUp ends the lag if nothing has fallen behind since number n.
func (l *indexLag) caughtUp(n uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n == l.latest {
		l.releaseLocked()
	}
}

// abandon lets the waiting queries go: what is under way now is a whole
// rebuild, too long to hold them for.
func (l *indexLag) abandon() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseLocked()
}

func (l *indexLag) releaseLocked() {
	if l.done != nil {
		close(l.done)
		l.done = nil
	}
}

// behind returns the channel closed when the index has caught up, or nil if it
// is not behind.
func (l *indexLag) behind() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.done
}

// repairedResolver is resolverOrWarn for a query whose answer would silently
// lack what the index has yet to record: it gives a repair under way
// s.repairWait to finish.
func (s *Server) repairedResolver(ctx context.Context) (*xref.Resolver, bool) {
	resolver, ok := s.resolverOrWarn(ctx)
	// Without an index there is nothing to repair: a cold build is not
	// waited for.
	behind := s.indexLag.behind()
	if !ok || behind == nil || s.repairWait <= 0 {
		return resolver, ok
	}
	limit := time.NewTimer(s.repairWait)
	defer limit.Stop()
	rpc.Await(ctx, func() {
		select {
		case <-behind:
		case <-limit.C:
		case <-ctx.Done():
		}
	})
	// The repair may have replaced it.
	return s.resolverOrWarn(ctx)
}

// onceRecorded runs query again, when the index has caught up, for as long as
// it fails for want of facts that are being recorded. It returns ctx's error
// if ctx ends the wait.
func (s *Server) onceRecorded(ctx context.Context, query func() ([]xref.Location, error)) ([]xref.Location, error) {
	for {
		// Taken first: the lag may end while query runs.
		behind := s.indexLag.behind()
		locs, err := query()
		if !errors.Is(err, store.ErrNotFound) {
			return locs, err
		}
		if behind == nil {
			behind = s.indexLag.behind()
		}
		if behind == nil {
			return locs, err
		}
		rpc.Await(ctx, func() {
			select {
			case <-behind:
			case <-ctx.Done():
			}
		})
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}
