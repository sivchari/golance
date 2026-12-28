package depexport

import (
	"context"
	"math"
	"sync"
)

// Closure holds packages and everything they import, checked declarations only
// and in parallel, sharing the work among all who ask. Unlike Cache it answers
// for packages that are never persisted as readily as for the others, and
// checks each once.
//
// It reads a mutable package's files at most once, so a caller discards it once
// those change.
type Closure struct {
	c   *Cache
	ctx context.Context

	mu sync.Mutex // guards w and b.tasks
	w  *walker
	b  *builder
	// set is what Package answers from, and what b checks into.
	set *decoded
	// filled brings a package into set, see fill. Guarded by mu.
	filled map[*node]func() error
}

// NewClosure returns a Closure that builds nothing more once ctx is done.
func (c *Cache) NewClosure(ctx context.Context) *Closure {
	b := c.newBuilder()
	b.lazy = true
	// One set for as long as the closure lasts: Package hands out what is in
	// it, and a second set would give a path a second identity.
	b.budget = math.MaxInt64
	return &Closure{c: c, ctx: ctx, w: c.newWalker(), b: b, set: b.share(), filled: make(map[*node]func() error)}
}

// schedule returns pkgPath's task, starting it if need be, or nil if pkgPath is
// not known.
func (cl *Closure) schedule(pkgPath string) *task {
	if pkgPath == unsafePath {
		return nil
	}
	cl.mu.Lock()
	defer cl.mu.Unlock()
	n := cl.w.node(pkgPath)
	if n == nil {
		return nil
	}
	return cl.b.schedule(cl.ctx, n)
}

// Start begins checking pkgPaths and what they import, and returns a function
// that waits for all of it, the persisting of what is persisted included, or
// until its own context is done. A package that fails is reported by
// Package, not by the wait.
func (cl *Closure) Start(pkgPaths []string) (wait func(context.Context) error) {
	tasks := cl.scheduleAll(pkgPaths)
	return func(ctx context.Context) error {
		for _, t := range tasks {
			select {
			case <-t.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
}

// Read reports whether cl has read pkgPath's files, and so may hold what they
// no longer declare.
func (cl *Closure) Read(pkgPath string) bool {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	_, ok := cl.w.nodes[pkgPath]
	return ok
}

func (cl *Closure) scheduleAll(pkgPaths []string) []*task {
	tasks := make([]*task, 0, len(pkgPaths))
	for _, path := range pkgPaths {
		if t := cl.schedule(path); t != nil {
			tasks = append(tasks, t)
		}
	}
	return tasks
}
