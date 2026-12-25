package server

import (
	"slices"

	"github.com/sivchari/golance/internal/graph"
)

// reindexProgress follows one reindex through the packages it affects, so that
// what the index records of each is published as soon as the package has been
// checked, and not before: until then it describes the state before the change,
// which the packages already checked do not.
type reindexProgress struct {
	s *Server

	affected []string
	pending  map[string]bool

	publisher *throttled
}

// startReindexProgress holds back the diagnostics of affected until each is
// checked. The caller must call end, and keep the index open until then.
func (s *Server) startReindexProgress(affected []string) *reindexProgress {
	p := &reindexProgress{
		s:        s,
		affected: affected,
		pending:  make(map[string]bool, len(affected)),
	}
	d := &s.indexDiags
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.updating == nil {
		d.updating, d.pending = make(map[string]int), make(map[string]int)
	}
	for _, pkgPath := range affected {
		p.pending[pkgPath] = true
		d.updating[pkgPath]++
		d.pending[pkgPath]++
	}
	p.publisher = startThrottled(s.publishIndexDiagnostics)
	return p
}

// checked releases the diagnostics of pkgPath, which the index now records as
// of the change.
func (p *reindexProgress) checked(pkgPath string) {
	d := &p.s.indexDiags
	d.mu.Lock()
	if p.pending[pkgPath] {
		delete(p.pending, pkgPath)
		release(d.pending, pkgPath)
	}
	d.mu.Unlock()

	p.publisher.due()
	if d.onChecked != nil {
		d.onChecked(pkgPath)
	}
}

// end releases whatever the reindex did not get to. The caller publishes.
func (p *reindexProgress) end() {
	p.publisher.end()

	d := &p.s.indexDiags
	d.mu.Lock()
	defer d.mu.Unlock()
	for pkgPath := range p.pending {
		release(d.pending, pkgPath)
	}
	for _, pkgPath := range p.affected {
		release(d.updating, pkgPath)
	}
	d.ended++
}

// release gives up one of the holds counts has on key.
func release(counts map[string]int, key string) {
	counts[key]--
	if counts[key] <= 0 {
		delete(counts, key)
	}
}

// reindexHolds reports whether a reindex under way has yet to check a package.
func (s *Server) reindexHolds() bool {
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	return len(s.indexDiags.pending) > 0
}

// pendingFilesLocked returns the files of the packages a reindex has yet to
// check. d.mu must be held.
func (d *indexDiagnostics) pendingFilesLocked(snap *graph.Snapshot) map[string]bool {
	files := make(map[string]bool)
	for pkgPath := range d.pending {
		if pkg, ok := snap.Package(pkgPath); ok {
			for _, file := range slices.Concat(pkg.GoFiles, pkg.TestGoFiles) {
				files[file] = true
			}
		}
	}
	return files
}

// reindexesEnded counts the reindexes that have ended.
func (s *Server) reindexesEnded() int {
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	return s.indexDiags.ended
}
