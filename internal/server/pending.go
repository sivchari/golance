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
	// mu guards seq and marks.
	mu  sync.Mutex
	seq uint64
	// marks holds the number of the latest event naming each package.
	marks map[string]uint64
	// set is what current returns, replaced when the packages in marks change.
	set atomic.Pointer[pendingSet]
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
// saying so. Any later read of it, or comparison, lifts the mark, whenever that
// began: a change it did not see has its own event or is found again.
func (p *pendingPackages) observe(pkgPath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, marked := p.marks[pkgPath]; marked {
		return
	}
	if p.marks == nil {
		p.marks = make(map[string]uint64)
	}
	p.marks[pkgPath] = 0 // before every event
	p.publishLocked()
}

// done forgets those of pkgPaths that no event after upTo names: their files
// have been read since.
func (p *pendingPackages) done(upTo uint64, pkgPaths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pkgPath := range pkgPaths {
		if p.marks[pkgPath] <= upTo {
			delete(p.marks, pkgPath)
		}
	}
	p.publishLocked()
}

// settle applies a comparison of the index with the files made after event
// upTo: stale is what it found out of date, and nothing else named up to then
// still is.
func (p *pendingPackages) settle(upTo uint64, stale []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.marks, func(_ string, seq uint64) bool { return seq <= upTo })
	p.addLocked(stale)
	p.publishLocked()
}

// addLocked names pkgPaths in one event. p.mu must be held.
func (p *pendingPackages) addLocked(pkgPaths []string) {
	if p.marks == nil {
		p.marks = make(map[string]uint64)
	}
	p.seq++
	for _, pkgPath := range pkgPaths {
		p.marks[pkgPath] = p.seq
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
