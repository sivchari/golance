package server

import (
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
)

// indexStatus is what a session still waits for of its workspace and facts
// index: whether one is to come, and the workspace packages changed since the
// index read them, from the event that says so (a save, a watched change, a
// comparison with the files) until they are read again. The zero value waits
// for nothing and has nothing unread. The index itself is Server.idx.
type indexStatus struct {
	// mu guards the fields below but api.
	mu sync.Mutex
	// changed, if a view waits, is closed at the next change that can end a
	// wait.
	changed chan struct{}

	phase indexPhase
	// loadErr is why the workspace is not coming, until a load succeeds.
	loadErr *workspaceLoadError
	// buildFailed and noticed keep each notice of a missing index to one per
	// index.
	buildFailed, noticed bool
	// uncompared is set while an index opened from disk has not been compared
	// with the files, so that what it has yet to read is not known.
	uncompared bool
	// asked and compared count the comparisons asked for and made.
	asked, compared uint64

	seq uint64
	// unread holds the events naming each package that no read has covered.
	unread map[string]unreadMark
	// observed holds the record each package was last found out of date in,
	// see observe.
	observed map[string]uint64
	// dependencies holds those said to have changed under the session, which
	// no read of its index need ever cover: another module's may be written
	// with no event here saying its records are behind.
	dependencies map[string]struct{}
	// api is what stale returns, replaced when its packages change.
	api atomic.Pointer[pendingSet]
}

// dependencyChanged records that the dependency pkgPath changed.
func (p *indexStatus) dependencyChanged(pkgPath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dependencies == nil {
		p.dependencies = make(map[string]struct{})
	}
	p.dependencies[pkgPath] = struct{}{}
}

// changedSinceRead returns the packages the records may be behind: the unread
// ones and the dependencies that changed. A nil p has none.
func (p *indexStatus) changedSinceRead() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.AppendSeq(slices.Collect(maps.Keys(p.unread)), maps.Keys(p.dependencies))
}

// indexPhase says whether an index is coming.
type indexPhase uint8

const (
	// indexSettled: nothing is under way, and Server.idx holds what there is.
	indexSettled    indexPhase = iota
	indexOpening               // the one on disk is being opened
	indexBuilding              // there was none; one is being built
	indexRebuilding            // the one there was is being replaced
	indexNone                  // none is coming
)

// coming reports whether an index is to come in phase p.
func (p indexPhase) coming() bool {
	return p == indexOpening || p == indexBuilding || p == indexRebuilding
}

// need is what a request has to be there before it can be answered.
type need uint8

const (
	// needWorkspace is a loaded workspace.
	needWorkspace need = iota
	// needOpened is no index still being opened from disk; there may be none.
	needOpened
	// needIndex is an index, all that is unread of which is few enough to be
	// read from checks, see Server.unrecordedUnits.
	needIndex
	// needCurrent is needIndex with every record importers depend on current.
	needCurrent
)

// arrival is what had happened when a query first found an index: it waits for
// what changed until then, the first comparison's findings included, and for
// nothing later, which might never end while files keep changing.
type arrival struct {
	taken      bool
	seq, asked uint64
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

// comingLocked reports whether something n asks for is still coming, given
// whether there is a workspace and an open index. p.mu must be held.
func (p *indexStatus) comingLocked(n need, at *arrival, loaded, open bool) bool {
	switch {
	case n == needOpened:
		return p.phase == indexOpening
	case n != needWorkspace && p.phase.coming():
		return true
	case n == needWorkspace || !open:
		// Until the load ends, nothing says whether an index is coming.
		return !loaded && p.loadErr == nil
	}
	if !at.taken {
		*at = arrival{taken: true, seq: p.seq, asked: p.asked}
	}
	if p.uncompared || p.awaitedLocked(at.seq, false) > markCheckLimit {
		return true
	}
	return n == needCurrent && (p.compared < at.asked || p.awaitedLocked(at.seq, true) > 0)
}

// awaitedLocked returns how many packages named by an event up to upTo are
// still to be read, only the stale ones if staleOnly. p.mu must be held.
func (p *indexStatus) awaitedLocked(upTo uint64, staleOnly bool) (n int) {
	for _, m := range p.unread {
		if m.first <= upTo && !m.failed && (m.stale || !staleOnly) {
			n++
		}
	}
	return n
}

// notifyLocked lets every waiting view look again. p.mu must be held.
func (p *indexStatus) notifyLocked() {
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

// update changes p under its lock and lets every waiting view look again.
func (p *indexStatus) update(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
	p.notifyLocked()
}

// enter records that the index is now in phase.
func (p *indexStatus) enter(phase indexPhase) {
	p.update(func() { p.phase = phase })
}

// arrived records that an index is installed.
func (p *indexStatus) arrived() {
	p.update(func() { p.phase, p.buildFailed, p.noticed = indexSettled, false, false })
}

// build records that a build is under way, of an index replacing another unless
// one was already being built where there was none.
func (p *indexStatus) build() {
	p.update(func() {
		if p.phase != indexBuilding {
			p.phase = indexRebuilding
		}
	})
}

// state returns the phase.
func (p *indexStatus) state() indexPhase {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase
}

// opened records that an index was opened from disk and is yet to be compared.
func (p *indexStatus) opened() {
	p.update(func() { p.uncompared = true })
}

// isUncompared reports whether an index opened from disk is yet to be compared.
func (p *indexStatus) isUncompared() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.uncompared
}

// compare records that the index opened from disk was compared with the files.
func (p *indexStatus) compare() {
	p.update(func() { p.uncompared = false })
}

// ask records that the index is to be compared with the files, and returns the
// comparison's number for answered.
func (p *indexStatus) ask() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked++
	return p.asked
}

// answered records that comparison n, and what it led to, is over.
func (p *indexStatus) answered(n uint64) {
	p.update(func() { p.compared = max(p.compared, n) })
}

// failLoad records that the workspace of failed is not coming.
func (p *indexStatus) failLoad(failed *workspaceLoadError) {
	p.update(func() { p.loadErr = failed })
}

// loaded records that there is a workspace.
func (p *indexStatus) loaded() {
	p.update(func() { p.loadErr = nil })
}

// loadError returns why the workspace is not coming, nil if it is or is there.
func (p *indexStatus) loadError() *workspaceLoadError {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loadErr
}

// failBuild records a failed build and reports whether it is the first since an
// index was there.
func (p *indexStatus) failBuild() (first bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	first, p.buildFailed = !p.buildFailed, true
	return first
}

// notice reports whether the client is yet to be told that there is no index.
func (p *indexStatus) notice() (first bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	first, p.noticed = !p.noticed, true
	return first
}

// reason says why there is no index.
func (p *indexStatus) reason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.loadErr != nil:
		return fmt.Sprintf("the workspace failed to load (%v)", p.loadErr.err)
	case p.buildFailed:
		return "the workspace index failed to build"
	case p.phase == indexNone:
		return "the workspace has no index"
	default:
		return "the workspace index is still building"
	}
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
	p.notifyLocked()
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
	p.notifyLocked()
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
	p.notifyLocked()
}

// everyPackage is what fail is given when nothing is going to be read.
func everyPackage(string) bool { return true }

// settle applies a comparison of the index with the files made after event
// upTo: stale is what it found out of date, and nothing else named up to then
// still is.
func (p *indexStatus) settle(upTo uint64, stale []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.unread, func(_ string, m unreadMark) bool { return m.last <= upTo })
	p.addLocked(true, stale)
	p.publishLocked()
	p.notifyLocked()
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
