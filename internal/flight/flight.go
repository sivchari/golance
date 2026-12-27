// Package flight shares one run of a function among the callers that ask for
// its result while it runs.
package flight

import "sync"

// Group runs one function at a time per key, whose result concurrent callers
// share. The zero Group is ready to use.
type Group[T any] struct {
	mu      sync.Mutex
	running map[string]func() (T, error)
}

// Do returns what fn returns, or, while a run for key is under way, what that
// run returns. A panic of the function reaches every caller sharing its run.
//
// Any of those callers may be the one whose goroutine runs it, so fn must not
// depend on running on its own caller's.
func (g *Group[T]) Do(key string, fn func() (T, error)) (T, error) {
	g.mu.Lock()
	run, ok := g.running[key]
	if !ok {
		run = sync.OnceValues(func() (T, error) {
			// Deferred so that a panicking fn does not stay under way.
			defer func() {
				g.mu.Lock()
				defer g.mu.Unlock()
				delete(g.running, key)
			}()
			return fn()
		})
		if g.running == nil {
			g.running = make(map[string]func() (T, error))
		}
		g.running[key] = run
	}
	g.mu.Unlock()
	return run()
}
