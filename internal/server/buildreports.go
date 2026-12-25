package server

import (
	"slices"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
)

// reportLinePrefix starts a line of the indexer's output holding the report of
// one package.
const reportLinePrefix = "REPORT "

// throttled calls a function on its own goroutine whenever it is due, no more
// often than every closedPublishInterval.
type throttled struct {
	pending, stop chan struct{}
	done          sync.WaitGroup
}

// startThrottled returns a throttled calling f. The caller must call end.
func startThrottled(f func()) *throttled {
	t := &throttled{pending: make(chan struct{}, 1), stop: make(chan struct{})}
	t.done.Go(func() {
		for {
			select {
			case <-t.stop:
				return
			case <-t.pending:
			}
			f()
			select {
			case <-t.stop:
				return
			case <-time.After(closedPublishInterval):
			}
		}
	})
	return t
}

// due asks for a call.
func (t *throttled) due() {
	select {
	case t.pending <- struct{}{}:
	default: // one is due already
	}
}

// end waits for a call under way and makes no more. A call still due is the
// caller's to make.
func (t *throttled) end() {
	close(t.stop)
	t.done.Wait()
}

// buildReports publishes what a build of the index finds as it goes. The build
// reports a package before it checks any that imports it, so that what a
// package is checked against is known when its report arrives.
type buildReports struct {
	s *Server

	mu      sync.Mutex
	reports []index.Report

	publisher *throttled
}

// startBuildReports returns the receiver of a build's reports. The caller must
// call end.
func (s *Server) startBuildReports() *buildReports {
	b := &buildReports{s: s}
	b.publisher = startThrottled(b.publish)
	return b
}

// add takes one report as the indexer wrote it out.
func (b *buildReports) add(encoded []byte) {
	ws := b.s.workspace()
	if ws == nil {
		return
	}
	report, err := index.DecodeReport(encoded, ws.root, RelativeIndexPaths(ws.root))
	if err != nil {
		b.s.logger.Printf("server: read workspace diagnostics: %v", err)
		return
	}
	b.mu.Lock()
	b.reports = append(b.reports, report)
	b.mu.Unlock()
	b.publisher.due()
}

// publish sends what the reports so far hold. It withdraws nothing: a package
// not reported yet may hold what was shown before.
func (b *buildReports) publish() {
	ws := b.s.workspace()
	if ws == nil {
		return
	}
	b.mu.Lock()
	// A package whose test files import one checked after it may yet turn out
	// to depend on an import that does not resolve.
	reports := slices.DeleteFunc(slices.Clone(b.reports), func(r index.Report) bool { return awaitsTestImport(ws.snap, r.PkgPath) })
	b.mu.Unlock()

	d := &b.s.indexDiags
	d.mu.Lock()
	defer d.mu.Unlock()
	want := closedFileDiagnostics(ws.snap, reports, b.s.overlay.ReadFile)
	b.s.addClauseFindings(ws, want)
	held := make(map[string]bool)
	for file := range d.published {
		if _, ok := want[file]; !ok {
			held[file] = true
		}
	}
	b.s.publishFromIndexLocked(want, held)
}

// end stops publishing. What is left is published from the database.
func (b *buildReports) end() {
	b.publisher.end()
}

// awaitsTestImport reports whether the test files of pkgPath import a package
// that is checked after it.
func awaitsTestImport(snap *graph.Snapshot, pkgPath string) bool {
	pkg, ok := snap.Package(pkgPath)
	return ok && slices.ContainsFunc(pkg.TestImports, func(imp string) bool { return checkedAfter(snap, pkg, imp) })
}

// withdrawPublished clears what was published from a build whose index was not
// installed, which nothing else would.
func (s *Server) withdrawPublished() {
	d := &s.indexDiags
	d.mu.Lock()
	defer d.mu.Unlock()
	for file := range d.published {
		if !s.spokenFor(file) {
			s.notifyDiagnostics(file, nil)
		}
	}
	d.published = nil
}
