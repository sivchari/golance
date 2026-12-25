package server

import (
	"context"
	"go/types"
	"slices"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/store"
)

// rootExportSource resolves a ROOT (workspace) package's export data
// straight from the facts index's own persisted blob — the same
// store.UnitBlob.Export internal/index.Build/Reindex already write for
// every root package they type-check, keyed by store.UnitPointer.BlobKey —
// instead of a full from-source check, whenever that blob is still known
// current for pkgPath's exact present state. This is what lets a warm
// cross-package query decode a root import in one CAS read instead of
// engineImporter's previous only option, a full check.Engine.GetPackage
// recheck of pkgPath's own whole transitive closure on every cold cache
// entry.
//
// A blob is only ever reused while index.PackageChanged reports pkgPath's
// recorded [store.UnitPointer] still matches its current on-disk content AND
// every direct dependency's current export hash — the same combined-key
// comparison Revalidate itself uses, so a dependency edited (and reindexed)
// elsewhere in the workspace correctly invalidates pkgPath's own stale blob
// too, not just an edit to pkgPath's own files. Unsaved edits are not its
// concern: engineImporter.affected routes the packages they matter to past
// this type, and every other package keeps reading the same export data.
type rootExportSource struct {
	graphSrc *check.GraphSource
	overlay  *overlay.Overlay
	idx      func() *indexState
	relative bool
}

// newRootExportSource returns a rootExportSource resolving against
// graphSrc's current (retargetable) snapshot, ov's live overlay state, and
// whatever *indexState idx currently reports — all three read fresh on
// every blob call, so a rootExportSource built once (at workspace
// construction, see setWorkspace) stays correct across every later
// setWorkspace reuse (graphSrc is retargeted in place, see
// check.GraphSource.Retarget) and every index (re)open (idx reads
// s.idx.Load() live), without needing any retargeting of its own.
func newRootExportSource(graphSrc *check.GraphSource, ov *overlay.Overlay, idx func() *indexState, relative bool) *rootExportSource {
	return &rootExportSource{graphSrc: graphSrc, overlay: ov, idx: idx, relative: relative}
}

// blob resolves pkgPath's persisted export data. ok is false whenever
// reusing it is not safe right now — see the type doc for the exact
// conditions — or whenever the index has nothing recorded for pkgPath at
// all (e.g. it was only just added to the workspace and not yet indexed).
func (r *rootExportSource) blob(ctx context.Context, pkgPath string) (data []byte, ok bool) {
	idx := r.idx()
	if idx == nil || idx.db == nil || idx.cas == nil {
		return nil, false
	}
	_, goFiles, pok := r.graphSrc.PackageDir(pkgPath)
	if !pok || len(goFiles) == 0 {
		return nil, false
	}
	changed, err := index.PackageExportChanged(ctx, r.graphSrc.Snapshot(), idx.db, pkgPath, index.DefaultToolchainFingerprint(), "", r.relative)
	if err != nil || changed {
		return nil, false
	}
	pointer, err := idx.db.GetUnit(ctx, store.Hash(pkgPath))
	if err != nil {
		return nil, false
	}
	blob, hit, err := idx.cas.Get(ctx, pointer.BlobKey)
	if err != nil || !hit {
		return nil, false
	}
	u, err := store.DecodeUnitBlob(blob)
	// Export data that could not be written is stored empty.
	if err != nil || len(u.Export) == 0 {
		return nil, false
	}
	return u.Export, true
}

// refersToWithheld reports whether pkg, decoded from export data blob returned,
// refers to a workspace package that is, or imports directly or not, one the
// index holds no export data for.
//
// Such a package is checked from its source, which makes other types than the
// ones pkg refers to, so that a value of one is not assignable to the other:
// pkg has to be checked from its source too. The imports are followed because
// pkg's export data names the packages of the types it mentions, not those
// that the rest of an imported package refers to.
func (r *rootExportSource) refersToWithheld(ctx context.Context, pkg *types.Package) bool {
	idx := r.idx()
	if idx == nil || idx.db == nil {
		return false
	}
	// Empty but for a broken package, and then there is nothing to walk.
	withheld := idx.db.Withheld()
	if withheld.Len() == 0 || ctx.Err() != nil {
		return false
	}
	snap := r.graphSrc.Snapshot()
	seen := make(map[string]bool)
	var reaches func(path string) bool
	reaches = func(path string) bool {
		if seen[path] || !r.graphSrc.IsRoot(path) {
			return false
		}
		seen[path] = true
		if withheld.Has(store.Hash(path)) {
			return true
		}
		p, ok := snap.Package(path)
		return ok && slices.ContainsFunc(p.Imports, reaches)
	}
	return slices.ContainsFunc(pkg.Imports(), func(ref *types.Package) bool { return reaches(ref.Path()) })
}
