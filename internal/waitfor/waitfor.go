// Package waitfor keeps computations that wait for each other's results from
// deadlocking.
package waitfor

import "sync"

// Graph records which computation is blocked on which. A computation
// registers its wait before blocking, and is refused when the wait would
// close a circle, so no circle of waiting computations ever forms. The zero
// value is ready to use. It is safe for concurrent use.
type Graph[T comparable] struct {
	mu    sync.Mutex
	waits map[T]map[T]int
}

// Wait records that from is about to block on to, and reports false, having
// recorded nothing, if to is from or is itself blocked, directly or not, on
// from. The caller calls done once it has stopped blocking.
func (g *Graph[T]) Wait(from, to T) (done func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaches(to, from, make(map[T]bool)) {
		return nil, false
	}
	if g.waits == nil {
		g.waits = make(map[T]map[T]int)
	}
	if g.waits[from] == nil {
		g.waits[from] = make(map[T]int)
	}
	g.waits[from][to]++
	return func() { g.release(from, to) }, true
}

// reaches reports whether from is to, or is blocked on something that
// reaches it. Callers must hold g.mu.
func (g *Graph[T]) reaches(from, to T, visited map[T]bool) bool {
	if from == to {
		return true
	}
	visited[from] = true
	for next := range g.waits[from] {
		if !visited[next] && g.reaches(next, to, visited) {
			return true
		}
	}
	return false
}

func (g *Graph[T]) release(from, to T) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waits[from][to]--
	if g.waits[from][to] > 0 {
		return
	}
	delete(g.waits[from], to)
	if len(g.waits[from]) == 0 {
		delete(g.waits, from)
	}
}
