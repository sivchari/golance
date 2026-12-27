package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
)

const (
	// closedRecheckDelay is how long the editor must be quiet before the
	// packages nothing is open in are checked against its unsaved content.
	closedRecheckDelay = 500 * time.Millisecond
	// closedRecheckLimit bounds the packages checked against one state of the
	// unsaved content. Importers are checked nearest first; those past the
	// bound keep what the index records of the saved files until the save.
	closedRecheckLimit = 500
	// closedPublishInterval spaces the publications of a running recheck.
	closedPublishInterval = 100 * time.Millisecond
)

// closedRecheck checks the packages nothing is open in that an unsaved edit
// affects, one at a time, from the editor's content. The next edit cancels it.
// The zero value is ready to use.
type closedRecheck struct {
	// delay and limit override closedRecheckDelay and closedRecheckLimit.
	delay time.Duration
	limit int

	mu     sync.Mutex
	timer  *time.Timer
	cancel context.CancelFunc
	// scheduled counts the requests; finished is the latest one carried out.
	scheduled, finished int
	stopped             bool
	// done holds the packages checked against the unsaved content sig
	// identifies, so that a cancellation that changes neither loses nothing.
	sig  [sha256.Size]byte
	done map[string]bool

	// run serializes passes.
	run sync.Mutex
}

// idle reports whether no recheck is waiting or running.
func (c *closedRecheck) idle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scheduled == c.finished
}

// scheduleClosedRecheck cancels a recheck under way and starts one once the
// editor has been quiet.
func (s *Server) scheduleClosedRecheck() {
	c := &s.closedRecheck
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	c.dropLocked()
	ctx, cancel := context.WithCancel(s.context())
	c.cancel = cancel
	c.scheduled++
	request := c.scheduled
	c.timer = time.AfterFunc(cmp.Or(c.delay, closedRecheckDelay), func() {
		if !s.spawn(func(context.Context) { s.recheckClosed(ctx, request) }) {
			c.finish(request)
		}
	})
}

// stopClosedRecheck drops the recheck waiting or running and schedules no more.
func (s *Server) stopClosedRecheck() {
	c := &s.closedRecheck
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	c.dropLocked()
	c.finished = c.scheduled
}

// dropLocked cancels the latest request, waiting or running.
func (c *closedRecheck) dropLocked() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.timer != nil {
		c.timer.Stop()
	}
}

// finish records that nothing more is to come of request, unless a later one
// has replaced it.
func (c *closedRecheck) finish(request int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scheduled == request {
		c.finished = request
		c.cancel()
	}
}

// invalidateClosedRecheck is scheduleClosedRecheck for a change to what the
// packages were checked against, which unmakes what was done so far.
func (s *Server) invalidateClosedRecheck() {
	c := &s.closedRecheck
	c.mu.Lock()
	c.done = nil
	c.mu.Unlock()
	// Without unsaved declarations or reports of them there is nothing to do.
	if paths, _ := s.unsaved.changed(); len(paths) > 0 || s.hasUnsavedReports() {
		s.scheduleClosedRecheck()
	}
}

// recheckClosed carries out request, the latest one unless ctx is canceled.
func (s *Server) recheckClosed(ctx context.Context, request int) {
	c := &s.closedRecheck
	c.run.Lock()
	defer c.run.Unlock()
	s.recheckPass(ctx)
	c.finish(request)
}

// recheckPass checks what is left to check of what the unsaved content
// affects.
func (s *Server) recheckPass(ctx context.Context) {
	ws := s.workspace()
	if ctx.Err() != nil || ws == nil || !s.indexDiags.verified.Load() {
		return
	}
	c := &s.closedRecheck
	paths, sig := s.unsaved.changed()
	targets := s.recheckTargets(ws, paths, cmp.Or(c.limit, closedRecheckLimit))
	s.keepUnsavedReports(targets)
	defer s.publishUnderIndex()

	var published time.Time
	for _, pkgPath := range c.remaining(sig, targets) {
		if ctx.Err() != nil {
			return
		}
		ended := s.reindexesEnded()
		report, ok := s.unsavedReport(ctx, ws, pkgPath)
		if ctx.Err() != nil {
			return
		}
		if !ok || !s.setUnsavedReport(&report, ended) {
			continue
		}
		c.checked(sig, pkgPath)
		if time.Since(published) >= closedPublishInterval {
			s.publishUnderIndex()
			published = time.Now()
		}
	}
}

// remaining returns those of targets not yet checked against the unsaved
// content sig identifies.
func (c *closedRecheck) remaining(sig [sha256.Size]byte, targets []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil || c.sig != sig {
		c.sig, c.done = sig, make(map[string]bool)
	}
	var out []string
	for _, pkgPath := range targets {
		if !c.done[pkgPath] {
			out = append(out, pkgPath)
		}
	}
	return out
}

// checked records that pkgPath has been checked against the unsaved content
// sig identifies.
func (c *closedRecheck) checked(sig [sha256.Size]byte, pkgPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done != nil && c.sig == sig {
		c.done[pkgPath] = true
	}
}

// unsavedReport checks pkgPath, which nothing is open in, from the editor's
// content and reports on it, false if it could not.
func (s *Server) unsavedReport(ctx context.Context, ws *workspace, pkgPath string) (index.Report, bool) {
	pkg, ok := ws.snap.Package(pkgPath)
	if !ok {
		return index.Report{}, false
	}
	cp, err := ws.engine.CheckDetached(ctx, pkg.Dir, isExternalTestOfRoot(ws.snap, pkg))
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("server: check %s against unsaved content: %v", pkgPath, err)
		}
		return index.Report{}, false
	}
	return index.NewReport(pkgPath, cp, check.Diagnostics(cp, s.overlay)), true
}

// recheckTargets returns up to limit packages whose check the unsaved content
// of paths can change and that no open package speaks for, nearest importers
// first.
func (s *Server) recheckTargets(ws *workspace, paths []string, limit int) []string {
	var queue []string
	seen := make(map[string]bool)
	for _, path := range paths {
		pkgPath, _, goFiles, ok := ws.graphSrc.PackageForFile(path)
		if !ok || !ws.graphSrc.IsRoot(pkgPath) {
			continue
		}
		if strings.HasSuffix(path, "_test.go") {
			pkgPath, ok = externalTestOf(ws.snap, pkgPath)
		} else {
			ok = slices.Contains(goFiles, path)
		}
		if ok && !seen[pkgPath] {
			seen[pkgPath] = true
			queue = append(queue, pkgPath)
		}
	}

	var targets []string
	for i := 0; i < len(queue) && len(targets) < limit; i++ {
		for _, importer := range ws.snap.Importers(queue[i]) {
			if !seen[importer] {
				seen[importer] = true
				queue = append(queue, importer)
			}
		}
		if pkg, ok := ws.snap.Package(queue[i]); ok && inWorkspace(ws.snap, pkg) && !s.allSpokenFor(pkg) {
			targets = append(targets, queue[i])
		}
	}
	return targets
}

// externalTestOf returns the external test package of pkgPath's directory.
func externalTestOf(snap *graph.Snapshot, pkgPath string) (string, bool) {
	for _, importer := range snap.Importers(pkgPath) {
		pkg, ok := snap.Package(importer)
		if ok && pkg.ForTest == pkgPath && isExternalTestOfRoot(snap, pkg) {
			return importer, true
		}
	}
	return "", false
}

// allSpokenFor reports whether open packages' checks speak for every file of
// pkg.
func (s *Server) allSpokenFor(pkg *graph.Package) bool {
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	for _, files := range [][]string{pkg.GoFiles, pkg.TestGoFiles} {
		for _, f := range files {
			if filepath.Dir(f) == pkg.Dir && !s.spokenFor(f) {
				return false
			}
		}
	}
	return true
}

// setUnsavedReport records r, made by a check begun when ended reindexes were
// over, and reports whether it could be. One that a reindex of the package
// overlapped may have read the states before and after a change at once; the
// end of that reindex asks for the check again.
func (s *Server) setUnsavedReport(r *index.Report, ended int) bool {
	d := &s.indexDiags
	d.mu.Lock()
	defer d.mu.Unlock()
	// Checked under mu, which clearing the reports holds too.
	if !d.verified.Load() || d.updating[r.PkgPath] > 0 || d.ended != ended {
		return false
	}
	if d.unsaved == nil {
		d.unsaved = make(map[string]index.Report)
	}
	d.unsaved[r.PkgPath] = *r
	return true
}

// keepUnsavedReports drops the reports of the packages not in pkgPaths.
func (s *Server) keepUnsavedReports(pkgPaths []string) {
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	for pkgPath := range s.indexDiags.unsaved {
		if !slices.Contains(pkgPaths, pkgPath) {
			delete(s.indexDiags.unsaved, pkgPath)
		}
	}
}

func (s *Server) hasUnsavedReports() bool {
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	return len(s.indexDiags.unsaved) > 0
}

// dropUnsavedReports cancels a recheck and forgets what was found.
func (s *Server) dropUnsavedReports() {
	c := &s.closedRecheck
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	c.done = nil
	c.finished = c.scheduled
	c.mu.Unlock()

	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	s.indexDiags.unsaved = nil
}

// publishUnderIndex is publishIndexDiagnostics for a caller that does not
// already keep the index open.
func (s *Server) publishUnderIndex() {
	idx := s.idx.Load()
	if idx == nil || !s.beginReindex(idx) {
		return
	}
	defer s.reindexWG.Done()
	s.publishIndexDiagnostics()
}

// withUnsaved returns reports with those of unsaved in place of the ones for
// the same packages.
func withUnsaved(reports []index.Report, unsaved map[string]index.Report) []index.Report {
	if len(unsaved) == 0 {
		return reports
	}
	out := slices.DeleteFunc(reports, func(r index.Report) bool {
		_, ok := unsaved[r.PkgPath]
		return ok
	})
	for _, r := range unsaved {
		out = append(out, r)
	}
	return out
}
