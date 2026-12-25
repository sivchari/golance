package server

import (
	"slices"
	"sync"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// withheldRoutes tells which workspace packages are, or import directly or not
// outside their tests, one the index holds no export data for, as of one set of
// those and one graph. A nil *withheldRoutes covers none.
//
// Such packages are checked from source together, in one sourcedView: the
// export data of one that imports a package without any refers to other types
// than that package checked from source declares, so decoding it would give
// the types they share a second identity.
type withheldRoutes struct {
	set    *store.UnitSet
	snap   *graph.Snapshot
	isRoot func(pkgPath string) bool

	// mu guards memo.
	mu   sync.Mutex
	memo map[string]bool
}

// covers reports whether pkgPath is checked from source for what w was made of.
func (w *withheldRoutes) covers(pkgPath string) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reaches(pkgPath)
}

// reaches is covers for a caller holding w.mu.
func (w *withheldRoutes) reaches(pkgPath string) bool {
	// Dependencies do not import workspace packages.
	if !w.isRoot(pkgPath) {
		return false
	}
	if found, ok := w.memo[pkgPath]; ok {
		return found
	}
	w.memo[pkgPath] = false // ends an import cycle
	found := w.set.Has(store.Hash(pkgPath))
	if !found {
		pkg, ok := w.snap.Package(pkgPath)
		found = ok && slices.ContainsFunc(pkg.Imports, w.reaches)
	}
	w.memo[pkgPath] = found
	return found
}

// units returns the set w was made of, nil for a nil w.
func (w *withheldRoutes) units() *store.UnitSet {
	if w == nil {
		return nil
	}
	return w.set
}

// withheld returns the routes of what the index now records without export
// data, nil if there is none of that. It reads nothing from the index.
func (ei *engineImporter) withheld() *withheldRoutes {
	idx := ei.rootExport.idx()
	if idx == nil || idx.db == nil {
		return nil
	}
	set := idx.db.Withheld()
	if set.Len() == 0 {
		return nil
	}
	snap := ei.graphSrc.Snapshot()
	ei.mu.Lock()
	defer ei.mu.Unlock()
	if ei.routes == nil || ei.routes.set != set || ei.routes.snap != snap {
		ei.routes = &withheldRoutes{set: set, snap: snap, isRoot: ei.graphSrc.IsRoot, memo: make(map[string]bool)}
	}
	return ei.routes
}
