package server

import (
	"context"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// markCheckLimit is how many packages one batch of watched changes is compared
// with the index for. A larger one is marked as it is: the comparison of the
// whole index that follows it settles what is pending.
const markCheckLimit = 32

// markOutdated marks pkgPath pending, after a change to the files at paths,
// unless its record still serves the packages importing it.
func (s *Server) markOutdated(ctx context.Context, pkgPath string, paths ...string) {
	if !s.recordServes(ctx, pkgPath, paths) {
		s.status.mark(pkgPath)
	}
}

// recordOutOfDate marks pkgPath, whose record was found out of date with no
// event saying so, and has it read again: without an event nothing else does.
func (s *Server) recordOutOfDate(pkgPath string) {
	ws, idx := s.workspace(), s.idx.Load()
	if ws == nil || idx == nil {
		return
	}
	var record uint64
	if idx.db != nil {
		// A record that cannot be read is told apart from no other.
		if pointer, err := idx.db.GetUnit(context.Background(), store.Hash(pkgPath)); err == nil {
			record = pointer.BlobKey
		}
	}
	if s.status.observe(pkgPath, record) {
		s.spawn(func(ctx context.Context) { _ = s.reindexIfStillCurrent(ctx, ws, idx, pkgPath) })
	}
}

// recordServes reports whether what the index records of pkgPath still serves
// its importers after a change to the files at paths: what it declares is what
// the record was built from. It is false if that cannot be told.
func (s *Server) recordServes(ctx context.Context, pkgPath string, paths []string) bool {
	ws, idx := s.workspace(), s.idx.Load()
	if ws == nil || idx == nil || idx.db == nil {
		return false
	}
	// A reindex under way may be recording what an earlier change declared.
	if s.status.stale().has(pkgPath) {
		return false
	}
	pkg, ok := ws.snap.Package(pkgPath)
	if !ok || slices.ContainsFunc(paths, func(path string) bool { return !s.inComparison(pkg, path) }) {
		return false
	}
	return exportUnchanged(ctx, ws, idx, pkgPath, RelativeIndexPaths(ws.root))
}

// inComparison reports whether comparing pkg with its record sees the file at
// path: the graph lists it, the index lists the directory for it, as for a test
// file, or it is no part of the package.
func (s *Server) inComparison(pkg *graph.Package, path string) bool {
	return strings.HasSuffix(path, "_test.go") || slices.Contains(pkg.GoFiles, path) || pkg.Excluded(path, s.overlay.ReadFile, false)
}

// exportUnchanged reports whether the export data idx records for pkgPath still
// describes it, false if that cannot be told.
func exportUnchanged(ctx context.Context, ws *workspace, idx *indexState, pkgPath string, relative bool) bool {
	changed, err := index.PackageExportChanged(ctx, ws.snap, idx.db, pkgPath, index.DefaultToolchainFingerprint(), "", relative)
	return err == nil && !changed
}

// outdated returns those of pkgPaths, found stale by a comparison of the index
// with the files, whose records no longer serve the packages importing them.
func (s *Server) outdated(ctx context.Context, ws *workspace, idx *indexState, pkgPaths []string) []string {
	// So many are rebuilt, not repaired, which settles them.
	if len(pkgPaths) > indexSeededRepairThreshold {
		return pkgPaths
	}
	relative := RelativeIndexPaths(ws.root)
	return slices.DeleteFunc(slices.Clone(pkgPaths), func(pkgPath string) bool {
		return exportUnchanged(ctx, ws, idx, pkgPath, relative)
	})
}

// recheckAfterWarmComparison rechecks the open files if the first comparison of
// an index opened from disk left packages pending: they may have been checked
// against what it records of those, and would be shown so until the repair.
func (s *Server) recheckAfterWarmComparison() {
	if !s.status.isUncompared() {
		return
	}
	// After the recheck is under way.
	defer s.status.compare()
	ws, pending := s.workspace(), s.status.stale()
	if ws == nil || pending == nil {
		return
	}
	s.logger.Printf("golance: index is behind for %d package(s); rechecking the open files", len(pending.paths))
	s.recheckOpenFilesAfterIndexReady(ws)
}
