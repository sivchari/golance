package server

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// reindexQueue keeps the runs bringing the index up to date from overlapping,
// and gathers what is asked for while one is under way for a single run after
// it, which reads it all as it is by then.
type reindexQueue struct {
	// turn is held by the run under way, until what it read is reported.
	turn sync.Mutex

	mu      sync.Mutex // guards the fields below
	pending map[string]bool
	working bool // a worker is there to take what is pending
}

// request queues pkgPath for run, having spawn start a worker if there is none.
// Only a session that is ending starts none, and it reads nothing more.
func (q *reindexQueue) request(pkgPath string, spawn func(func(context.Context)) bool, run func(context.Context, []string)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = make(map[string]bool)
	}
	q.pending[pkgPath] = true
	if !q.working {
		q.working = spawn(func(ctx context.Context) { q.work(ctx, spawn, run) })
	}
}

// work runs run over what is pending, then hands on to another worker. With
// nothing pending it ends, in the step that finds so: a later request starts a
// new one.
func (q *reindexQueue) work(ctx context.Context, spawn func(func(context.Context)) bool, run func(context.Context, []string)) {
	pkgPaths := q.take()
	if len(pkgPaths) == 0 {
		return
	}
	// Deferred, so that a run which panics does not leave the rest unread.
	defer spawn(func(ctx context.Context) { q.work(ctx, spawn, run) })
	run(ctx, pkgPaths)
}

// take returns and forgets what is pending.
func (q *reindexQueue) take() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	pkgPaths := slices.Sorted(maps.Keys(q.pending))
	clear(q.pending)
	q.working = len(pkgPaths) > 0
	return pkgPaths
}
