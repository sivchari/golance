package server

import (
	"context"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/store"
)

// rootExportSource resolves a ROOT (workspace) package's export data
// straight from the facts index's own persisted blob — the same
// store.UnitBlob.Export internal/index.Build/ReindexPackages already write for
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
// comparison CompareStale itself uses, so a dependency edited (and reindexed)
// elsewhere in the workspace correctly invalidates pkgPath's own stale blob
// too, not just an edit to pkgPath's own files. Unsaved edits are not its
// concern: engineImporter.affected routes the packages they matter to past
// this type, and every other package keeps reading the same export data.
type rootExportSource struct {
	graphSrc *check.GraphSource
	overlay  *overlay.Overlay
	idx      func() *indexState
	relative bool
	// outOfDate, if set, is told of a package whose record blob finds out of
	// date, so that later checks take it from source together with those
	// importing it.
	outOfDate func(pkgPath string)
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

// current reports whether the export data idx records for pkgPath still
// describes it, telling outOfDate if it does not.
func (r *rootExportSource) current(ctx context.Context, idx *indexState, pkgPath string) bool {
	changed, err := index.PackageExportChanged(ctx, r.graphSrc.Snapshot(), idx.db, pkgPath, index.DefaultToolchainFingerprint(), "", r.relative)
	if err != nil {
		return false
	}
	if changed && r.outOfDate != nil {
		r.outOfDate(pkgPath)
	}
	return !changed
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
	// A dependency has no record to be out of date: told to outOfDate, it
	// would be indexed with every package importing it.
	if !pok || len(goFiles) == 0 || !r.graphSrc.IsRoot(pkgPath) {
		return nil, false
	}
	if !r.current(ctx, idx, pkgPath) {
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
