package depexport

import (
	"context"
	"sync"
)

// Closure produces the export data of packages and everything they import,
// declarations only and in parallel, sharing the work among all who ask. Unlike
// Cache it answers for packages that are never persisted as readily as for the
// others, and checks each once.
//
// It reads a mutable package's files at most once, so a caller discards it once
// those change.
type Closure struct {
	c   *Cache
	ctx context.Context

	mu sync.Mutex // guards w and b.tasks
	w  *walker
	b  *builder
}

// NewClosure returns a Closure that builds nothing more once ctx is done.
func (c *Cache) NewClosure(ctx context.Context) *Closure {
	b := c.newBuilder()
	b.lazy = true
	return &Closure{c: c, ctx: ctx, w: c.newWalker(), b: b}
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
// ExportData, not by the wait.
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

func (cl *Closure) scheduleAll(pkgPaths []string) []*task {
	tasks := make([]*task, 0, len(pkgPaths))
	for _, path := range pkgPaths {
		if t := cl.schedule(path); t != nil {
			tasks = append(tasks, t)
		}
	}
	return tasks
}

// Prefetch produces the export data of pkgPaths, all at once, for a caller
// about to ask for each in turn. It returns early once ctx is done.
func (cl *Closure) Prefetch(ctx context.Context, pkgPaths []string) {
	var wg sync.WaitGroup
	for _, t := range cl.scheduleAll(pkgPaths) {
		wg.Go(func() {
			select {
			case <-t.ready:
			case <-ctx.Done():
				return
			}
			if t.res.export != nil && ctx.Err() == nil {
				// A failure reaches whoever asks for the data.
				_, _ = t.res.export()
			}
		})
	}
	wg.Wait()
}

// ExportData implements typecheck.ExportSource, building pkgPath's closure if
// it has not been started. ok is false for a package that is not known.
func (cl *Closure) ExportData(pkgPath string) ([]byte, bool, error) {
	if err := cl.ctx.Err(); err != nil {
		return nil, false, err
	}
	t := cl.schedule(pkgPath)
	if t == nil {
		return nil, false, nil
	}
	select {
	case <-t.ready:
	case <-cl.ctx.Done():
		return nil, false, cl.ctx.Err()
	}
	data, err := cl.c.data(cl.ctx, t)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}
