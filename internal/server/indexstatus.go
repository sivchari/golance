package server

import (
	"maps"
	"slices"
	"sync"
	"sync/atomic"
)

// indexStatus is what a session's facts index has yet to read: the workspace
// packages changed since it read them, from the event that says so (a save, a
// watched change, a comparison with the files) until they are read again. The
// zero value has none.
type indexStatus struct {
	// mu guards seq, unread and observed.
	mu  sync.Mutex
	seq uint64
	// unread holds the events naming each package that no read has covered.
	unread map[string]unreadMark
	// observed holds the record each package was last found out of date in,
	// see observe.
	observed map[string]uint64
	// api is what stale returns, replaced when its packages change.
	api atomic.Pointer[pendingSet]
}

// unreadMark is the events naming a package that no read of it has covered.
type unreadMark struct {
	// first and last number the oldest and the latest of them.
	first, last uint64
	// stale is set if the record no longer serves the packages importing it.
	stale bool
	// failed is set once no read is coming: the last one did not succeed.
	failed bool
}

// pendingSet is an unchanging set of import paths, nil being the empty one.
type pendingSet struct {
	paths map[string]struct{}
}

// has reports whether s holds pkgPath.
func (s *pendingSet) has(pkgPath string) bool {
	if s == nil {
		return false
	}
	_, ok := s.paths[pkgPath]
	return ok
}

// stale returns the packages whose records no longer serve their importers, nil
// if there are none, and the same set until they change. A nil p has none.
func (p *indexStatus) stale() *pendingSet {
	if p == nil {
		return nil
	}
	return p.api.Load()
}

// paths returns every unread package.
func (p *indexStatus) paths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Collect(maps.Keys(p.unread))
}

// latest returns the number of the latest event, by which a later read or
// settle tells what was read after which event.
func (p *indexStatus) latest() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seq
}

// wrote records that files of pkgPaths were written.
func (p *indexStatus) wrote(pkgPaths ...string) { p.add(false, pkgPaths) }

// mark records that what pkgPaths declare may no longer be what is recorded.
func (p *indexStatus) mark(pkgPaths ...string) { p.add(true, pkgPaths) }

// add names pkgPaths in one event.
func (p *indexStatus) add(stale bool, pkgPaths []string) {
	if len(pkgPaths) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addLocked(stale, pkgPaths)
	p.publishLocked()
}

// observe marks pkgPath, whose record was found out of date with no event
// saying so, and reports whether it is to be read again. Any later read of it,
// or comparison, lifts the mark, whenever that began: a change it did not see
// has its own event or is found again. A record already found so is not read
// for again, as that read left it as it was.
func (p *indexStatus) observe(pkgPath string, record uint64) (read bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unread[pkgPath].stale {
		return false
	}
	if p.unread == nil {
		p.unread = make(map[string]unreadMark)
	}
	if p.observed == nil {
		p.observed = make(map[string]uint64)
	}
	last, again := p.observed[pkgPath]
	read = !again || last != record
	p.observed[pkgPath] = record
	m, marked := p.unread[pkgPath] // if not, before every event
	if !marked || read {
		m.failed = !read
	}
	m.stale = true
	p.unread[pkgPath] = m
	p.publishLocked()
	return read
}

// read forgets those of pkgPaths that no event after upTo names: their files
// have been read since.
func (p *indexStatus) read(upTo uint64, pkgPaths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pkgPath := range pkgPaths {
		switch m, marked := p.unread[pkgPath]; {
		case !marked:
		case m.last <= upTo:
			delete(p.unread, pkgPath)
		default:
			m.first = max(m.first, upTo+1)
			p.unread[pkgPath] = m
		}
	}
	p.publishLocked()
}

// recorded is read for those of pkgPaths whose records still serve their
// importers: that the index has their files says nothing of what else a stale
// record was made from.
func (p *indexStatus) recorded(upTo uint64, pkgPaths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pkgPath := range pkgPaths {
		if m, marked := p.unread[pkgPath]; marked && !m.stale && m.last <= upTo {
			delete(p.unread, pkgPath)
		}
	}
}

// fail records that no read is coming for those of the packages wanted says
// that no event after upTo names. They stay unread.
func (p *indexStatus) fail(upTo uint64, wanted func(pkgPath string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for pkgPath, m := range p.unread {
		if m.last <= upTo && wanted(pkgPath) {
			m.failed = true
			p.unread[pkgPath] = m
		}
	}
}

// everyPackage is what fail is given when nothing is going to be read.
func everyPackage(string) bool { return true }

// awaited returns how many packages named by an event up to upTo are still to
// be read.
func (p *indexStatus) awaited(upTo uint64) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range p.unread {
		if m.first <= upTo && !m.failed {
			n++
		}
	}
	return n
}

// settle applies a comparison of the index with the files made after event
// upTo: stale is what it found out of date, and nothing else named up to then
// still is.
func (p *indexStatus) settle(upTo uint64, stale []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.unread, func(_ string, m unreadMark) bool { return m.last <= upTo })
	p.addLocked(true, stale)
	p.publishLocked()
}

// addLocked names pkgPaths in one event. p.mu must be held.
func (p *indexStatus) addLocked(stale bool, pkgPaths []string) {
	if p.unread == nil {
		p.unread = make(map[string]unreadMark)
	}
	p.seq++
	for _, pkgPath := range pkgPaths {
		m, marked := p.unread[pkgPath]
		if !marked {
			m.first = p.seq
		}
		m.last, m.failed, m.stale = p.seq, false, m.stale || stale
		p.unread[pkgPath] = m
	}
}

// publishLocked makes stale return the stale packages in p.unread. p.mu must be
// held.
func (p *indexStatus) publishLocked() {
	paths := make(map[string]struct{})
	for pkgPath, m := range p.unread {
		if m.stale {
			paths[pkgPath] = struct{}{}
		}
	}
	switch old := p.api.Load(); {
	case len(paths) == 0:
		p.api.Store(nil)
	case old == nil || !maps.Equal(old.paths, paths):
		p.api.Store(&pendingSet{paths: paths})
	}
}
