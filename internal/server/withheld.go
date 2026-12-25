package server

import (
	"slices"
	"sync"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// unindexed is the workspace packages the index cannot serve at one moment:
// those it holds no export data for, and those whose files changed since it
// read them.
type unindexed struct {
	withheld *store.UnitSet
	pending  *pendingSet
}

// empty reports whether the index serves every package.
func (u unindexed) empty() bool { return u.withheld.Len() == 0 && u.pending == nil }

// has reports whether pkgPath is one of those the index cannot serve.
func (u unindexed) has(pkgPath string) bool {
	return u.pending.has(pkgPath) || u.withheld.Len() > 0 && u.withheld.Has(store.Hash(pkgPath))
}

// sourceRoutes tells which workspace packages are, or import directly or not
// outside their tests, one the index cannot serve, as of one unindexed and one
// graph. A nil *sourceRoutes covers none.
//
// Such packages are checked from source together, in one sourcedView: the
// export data of one that imports a package checked from source refers to
// other types than that check declares, so decoding it would give the types
// they share a second identity.
type sourceRoutes struct {
	of     unindexed
	snap   *graph.Snapshot
	isRoot func(pkgPath string) bool

	// mu guards memo.
	mu   sync.Mutex
	memo map[string]bool
}

// covers reports whether pkgPath is checked from source for what r was made of.
func (r *sourceRoutes) covers(pkgPath string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reaches(pkgPath)
}

// reaches is covers for a caller holding r.mu.
func (r *sourceRoutes) reaches(pkgPath string) bool {
	// Dependencies do not import workspace packages.
	if !r.isRoot(pkgPath) {
		return false
	}
	if found, ok := r.memo[pkgPath]; ok {
		return found
	}
	r.memo[pkgPath] = false // ends an import cycle
	found := r.of.has(pkgPath)
	if !found {
		pkg, ok := r.snap.Package(pkgPath)
		found = ok && slices.ContainsFunc(pkg.Imports, r.reaches)
	}
	r.memo[pkgPath] = found
	return found
}

// key returns what r was made of, the zero value for a nil r.
func (r *sourceRoutes) key() unindexed {
	if r == nil {
		return unindexed{}
	}
	return r.of
}

// sourceRoutes returns the routes of what the index cannot serve now, nil if it
// serves everything. It reads nothing from the index.
func (ei *engineImporter) sourceRoutes() *sourceRoutes {
	idx := ei.rootExport.idx()
	if idx == nil || idx.db == nil {
		return nil
	}
	of := unindexed{withheld: idx.db.Withheld(), pending: ei.pending.current()}
	if of.empty() {
		return nil
	}
	snap := ei.graphSrc.Snapshot()
	ei.mu.Lock()
	defer ei.mu.Unlock()
	if ei.routes == nil || ei.routes.of != of || ei.routes.snap != snap {
		ei.routes = &sourceRoutes{of: of, snap: snap, isRoot: ei.graphSrc.IsRoot, memo: make(map[string]bool)}
	}
	return ei.routes
}
