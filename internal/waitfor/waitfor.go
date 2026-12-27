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
	waits map[T]map[*wait[T]]bool
}

// wait is one computation blocked on another.
type wait[T comparable] struct {
	on T
	// until ends the wait: any one of these closing does.
	until []<-chan struct{}
}

// over reports whether what was waited for has happened, whether or not the
// waiter has run since.
func (w *wait[T]) over() bool {
	for _, c := range w.until {
		select {
		case <-c:
			return true
		default:
		}
	}
	return false
}

// Wait records that from is about to block on to, and reports false, having
// recorded nothing, if to is from or is itself blocked, directly or not, on
// from. The caller calls done once it has stopped blocking.
//
// until are the channels the caller blocks on. A wait is over as soon as one
// is closed: a waiter not yet scheduled again holds nobody up, and counting
// it as blocked would refuse waits that close no circle.
func (g *Graph[T]) Wait(from, to T, until ...<-chan struct{}) (done func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaches(to, from, make(map[T]bool)) {
		return nil, false
	}
	if g.waits == nil {
		g.waits = make(map[T]map[*wait[T]]bool)
	}
	if g.waits[from] == nil {
		g.waits[from] = make(map[*wait[T]]bool)
	}
	w := &wait[T]{on: to, until: until}
	g.waits[from][w] = true
	return func() { g.release(from, w) }, true
}

// reaches reports whether from is to, or is blocked on something that
// reaches it. Callers must hold g.mu.
func (g *Graph[T]) reaches(from, to T, visited map[T]bool) bool {
	if from == to {
		return true
	}
	visited[from] = true
	for w := range g.waits[from] {
		if !w.over() && !visited[w.on] && g.reaches(w.on, to, visited) {
			return true
		}
	}
	return false
}

func (g *Graph[T]) release(from T, w *wait[T]) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.waits[from], w)
	if len(g.waits[from]) == 0 {
		delete(g.waits, from)
	}
}
