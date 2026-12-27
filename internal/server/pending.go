package server

import (
	"maps"
	"sync"
	"sync/atomic"
)

// pendingPackages is the workspace packages whose files the facts index may no
// longer describe: from the event that says so (a save, a watched change, a
// comparison with the files) until they are read again. The zero value has
// none.
type pendingPackages struct {
	// mu guards seq, marks and observed.
	mu  sync.Mutex
	seq uint64
	// marks holds the events naming each package that no read has covered.
	marks map[string]unreadMark
	// observed holds the record each package was last found out of date in,
	// see observe.
	observed map[string]uint64
	// set is what current returns, replaced when the packages in marks change.
	set atomic.Pointer[pendingSet]
}

// unreadMark is the events naming a package that no read of it has covered.
type unreadMark struct {
	// first and last number the oldest and the latest of them.
	first, last uint64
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

// current returns the pending packages, nil if there are none, and the same set
// until they change. A nil p has none.
func (p *pendingPackages) current() *pendingSet {
	if p == nil {
		return nil
	}
	return p.set.Load()
}

// latest returns the number of the latest event, by which a later done or
// settle tells what was read after which event.
func (p *pendingPackages) latest() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seq
}

// mark records that the files of pkgPaths changed.
func (p *pendingPackages) mark(pkgPaths ...string) {
	if len(pkgPaths) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addLocked(pkgPaths)
	p.publishLocked()
}

// observe marks pkgPath, whose record was found out of date with no event
// saying so, and reports whether it is to be read again. Any later read of it,
// or comparison, lifts the mark, whenever that began: a change it did not see
// has its own event or is found again. A record already found so is not read
// for again, as that read left it as it was.
func (p *pendingPackages) observe(pkgPath string, record uint64) (read bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, marked := p.marks[pkgPath]; marked {
		return false
	}
	if p.marks == nil {
		p.marks = make(map[string]unreadMark)
	}
	if p.observed == nil {
		p.observed = make(map[string]uint64)
	}
	last, again := p.observed[pkgPath]
	read = !again || last != record
	p.observed[pkgPath] = record
	p.marks[pkgPath] = unreadMark{failed: !read} // before every event
	p.publishLocked()
	return read
}

// done forgets those of pkgPaths that no event after upTo names: their files
// have been read since.
func (p *pendingPackages) done(upTo uint64, pkgPaths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pkgPath := range pkgPaths {
		switch m, marked := p.marks[pkgPath]; {
		case !marked:
		case m.last <= upTo:
			delete(p.marks, pkgPath)
		default:
			m.first = max(m.first, upTo+1)
			p.marks[pkgPath] = m
		}
	}
	p.publishLocked()
}

// fail records that no read is coming for those of the packages wanted says
// that no event after upTo names. They stay pending.
func (p *pendingPackages) fail(upTo uint64, wanted func(pkgPath string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for pkgPath, m := range p.marks {
		if m.last <= upTo && wanted(pkgPath) {
			m.failed = true
			p.marks[pkgPath] = m
		}
	}
}

// everyPackage is what fail is given when nothing is going to be read.
func everyPackage(string) bool { return true }

// awaited returns how many packages named by an event up to upTo are still to
// be read.
func (p *pendingPackages) awaited(upTo uint64) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range p.marks {
		if m.first <= upTo && !m.failed {
			n++
		}
	}
	return n
}

// settle applies a comparison of the index with the files made after event
// upTo: stale is what it found out of date, and nothing else named up to then
// still is.
func (p *pendingPackages) settle(upTo uint64, stale []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.marks, func(_ string, m unreadMark) bool { return m.last <= upTo })
	p.addLocked(stale)
	p.publishLocked()
}

// addLocked names pkgPaths in one event. p.mu must be held.
func (p *pendingPackages) addLocked(pkgPaths []string) {
	if p.marks == nil {
		p.marks = make(map[string]unreadMark)
	}
	p.seq++
	for _, pkgPath := range pkgPaths {
		m, marked := p.marks[pkgPath]
		if !marked {
			m.first = p.seq
		}
		m.last, m.failed = p.seq, false
		p.marks[pkgPath] = m
	}
}

// publishLocked makes current return the packages in p.marks. p.mu must be
// held.
func (p *pendingPackages) publishLocked() {
	if len(p.marks) == 0 {
		p.set.Store(nil)
		return
	}
	if old := p.set.Load(); old != nil && len(old.paths) == len(p.marks) && p.marksOnlyLocked(old) {
		return
	}
	paths := make(map[string]struct{}, len(p.marks))
	for pkgPath := range p.marks {
		paths[pkgPath] = struct{}{}
	}
	p.set.Store(&pendingSet{paths: paths})
}

// marksOnlyLocked reports whether every package in p.marks is in s. p.mu must
// be held.
func (p *pendingPackages) marksOnlyLocked(s *pendingSet) bool {
	for pkgPath := range p.marks {
		if !s.has(pkgPath) {
			return false
		}
	}
	return true
}
