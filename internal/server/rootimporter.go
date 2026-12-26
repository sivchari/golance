package server

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// engineImporter adapts depCacheHolder's own dependency importer into a
// check.Importer for check.Engine's own dependency resolution: while the
// facts index is ready (see importer's own doc for the cold-build
// exception), a ROOT (workspace) package that unsaved edits have made the
// index's export data wrong about is type-checked from the editor's content
// (see affected). Every other ROOT package import tries
// two tiers, in order, before ever falling through to depCache's ordinary
// export-data path (which has no persistent cache at all for a root
// package — internal/depexport.Cache only ever persists GOROOT/GOMODCACHE
// directories — and so would re-source-check that package's whole
// transitive closure on every single query, the cause of a warm
// cross-package hover/definition hang the first of engineImporter's two
// tiers below already fixed once, and its own cold-cache-entry latency this
// second tier now also addresses):
//
//  1. decodeRoot: pkgPath's export data straight from the facts index's own
//     already-persisted blob (rootExportSource), whenever that blob is
//     still known current — a single CAS read plus a gcexportdata decode,
//     with no type-checking at all. This is the common case for a root
//     package the SERVER itself has not edited (or reindexed) since the
//     index last built it: everything the indexer subprocess already
//     checked once, during the cold build, is reused here instead of
//     rechecked.
//  2. fallback's own Get/commit cache (check.Engine.GetPackage), for
//     whatever decodeRoot could not answer (no index yet, or a package the
//     index's own content-hash comparison reports stale) — a full, overlay-aware, content-hash-validated recheck of
//     THAT ONE package, its own imports resolved through this identical
//     importer (so a further-stale import recurses into fallback again,
//     never into a full recursive re-check of the whole closure). fallback
//     is a SEPARATE, small check.Engine from the one this importer itself
//     feeds — never that Engine's own cache — precisely so this tier's cost
//     is bounded independent of workspace size instead of scaling engine's
//     cache to the whole root-package closure; see setWorkspace's own
//     construction of it for the full reasoning and the regression that
//     drove the split.
//
// fallback is set once, right after check.New returns the Engine it names —
// a two-phase construction (check.New needs this importer's method value
// before the Engine it will call it against exists) resolved the same way
// setWorkspace resolves the rest of its own construction: check.New never
// calls the importer synchronously during construction, only later during
// an actual recheck, so setting fallback afterward, before any concurrent
// use, is safe. See setWorkspace for the exact construction order.
type engineImporter struct {
	depCache   *depCacheHolder
	graphSrc   *check.GraphSource
	rootExport *rootExportSource
	fallback   *check.Engine
	local      localDeps

	// unsaved names the open files whose declarations the index does not
	// hold, see affected.
	unsaved *unsavedAPI
	// pending names the packages whose files changed since the index read
	// them, see sourceRoutes. A nil one names none.
	pending *pendingPackages
	// goVersion, if set, returns the Go version of the module enclosing a
	// directory, as check.Options.GoVersion does.
	goVersion func(dir string) string

	// mu guards the memos below: decodeRoot's successful results by import
	// path, the current sourcedView, sourceRoutes' last result, and closure's
	// results by import path for closureSnap.
	mu          sync.Mutex
	decoded     map[string]rootDecode
	sourced     *sourcedView
	routes      *sourceRoutes
	closureSnap *graph.Snapshot
	closures    map[string]map[string]bool
}

// decodeTarget is the (fset, cache) pair one check decodes every import
// into. A depCacheHolder's cache is replaced, never reused, whenever any of
// its entries is dropped.
type decodeTarget struct {
	fset  *token.FileSet
	cache *typecheck.Cache
}

// decodeTarget returns the pair export data is currently decoded into.
func (d *depCacheHolder) decodeTarget() decodeTarget {
	d.mu.Lock()
	defer d.mu.Unlock()
	return decodeTarget{fset: d.fset, cache: d.cache}
}

// importerInto returns an importer of dependencies decoding into target, for
// use while the index is ready.
func (d *depCacheHolder) importerInto(target decodeTarget) types.ImporterFrom {
	return typecheck.NewImporter(target.fset, nil, d.exports, target.cache)
}

// decodeCache returns the current pair's cache.
func (d *depCacheHolder) decodeCache() *typecheck.Cache {
	return d.decodeTarget().cache
}

// pinnedImporter returns d.importer's importer together with the pair it
// decodes into, retrying if the pair is replaced in between.
func (d *depCacheHolder) pinnedImporter() (types.ImporterFrom, decodeTarget) {
	for {
		before := d.decodeTarget()
		imp := d.importer()
		if after := d.decodeTarget(); after == before {
			return imp, after
		}
	}
}

// rootDecode is one decodeRoot result together with everything it was
// derived from: the index database, the graph snapshot, the decode cache
// (which depCacheHolder replaces whenever an invalidation names a package)
// and the package's files on disk.
type rootDecode struct {
	db     *store.DB
	snap   *graph.Snapshot
	cache  *typecheck.Cache
	stamps []fileStamp
	pkg    *types.Package
}

// fileStamp is a file's or directory's modification time and size.
type fileStamp struct {
	path    string
	modTime time.Time
	size    int64
}

// unchanged reports whether s still describes its file.
func (s fileStamp) unchanged() bool {
	info, err := os.Stat(s.path)
	return err == nil && info.ModTime().Equal(s.modTime) && info.Size() == s.size
}

// packageStamps stamps dir, so that an added or removed file is noticed, and
// every Go file in it. ok is false if any of them cannot be read.
func packageStamps(dir string) (stamps []fileStamp, ok bool) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, false
	}
	stamps = []fileStamp{{path: dir, modTime: info.ModTime(), size: info.Size()}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		info, err := os.Stat(path)
		if err != nil {
			return nil, false
		}
		stamps = append(stamps, fileStamp{path: path, modTime: info.ModTime(), size: info.Size()})
	}
	return stamps, true
}

// importer implements check.Importer. It only wraps depCache's own importer
// with rootAwareImporter while the facts index is ready (ei.depCache.
// indexReady()): during a cold index build, a root package's import stays
// unresolved for the whole build window instead, exactly as it did before
// this type existed — see depCacheHolder.importer's own cold-index-build
// gate doc for why (bounding the server's own memory while the indexer
// subprocess is already checking the same packages). Resolving it eagerly
// through fallback.GetPackage (or decodeRoot, which itself defers to the
// same gate — see rootExportSource's own doc) during that window would
// reintroduce a form of the same problem: every root package transitively
// reachable from whatever file happens to be open would get type-checked by
// the server's own Engine concurrently with the indexer doing the same
// work.
func (ei *engineImporter) importer(ctx context.Context) types.ImporterFrom {
	base, target := ei.depCache.pinnedImporter()
	// The index may have become ready since base was taken: a closure's
	// packages are a set of their own, which nothing decoded into target may
	// join.
	if _, cold := base.(*closureImporter); cold || !ei.depCache.indexReady() {
		return base
	}
	decodeRoot := func(ctx context.Context, pkgPath string) (*types.Package, bool) {
		return ei.decodeRoot(ctx, pkgPath, target)
	}
	imp := &rootAwareImporter{ctx: ctx, base: base, isRoot: ei.graphSrc.IsRoot, getRoot: ei.fallback.GetPackage, decodeRoot: decodeRoot, rootBlob: ei.rootExport.blob}
	// checking holds the packages this check is type-checking from the
	// editor's content: one reached again round an import cycle would be
	// checked without end. Waits between checks are Engine's to watch.
	checking := make(map[string]bool)
	fromContent := func(pkgPath string, typeCheck func() (*types.Package, error)) (*types.Package, bool, error) {
		if checking[pkgPath] {
			return nil, true, fmt.Errorf("server: %s: %w", pkgPath, check.ErrImportCycle)
		}
		checking[pkgPath] = true
		defer delete(checking, pkgPath)
		pkg, err := typeCheck()
		return pkg, true, err
	}
	// view is the check's, from its first import that needs one on.
	var view *sourcedView
	// What the index cannot serve is settled for the whole check: deciding
	// again could give one package both identities.
	routes := ei.sourceRoutes()
	imp.sourceRoot = func(ctx context.Context, pkgPath string) (*types.Package, bool, error) {
		sig, unsaved := ei.affected(pkgPath)
		if !unsaved && !routes.covers(pkgPath) {
			return nil, false, nil
		}
		if view == nil {
			view = ei.sourcedView(sourcedView{sig: sig, snap: ei.graphSrc.Snapshot(), cache: target.cache, unindexed: routes.key()})
		}
		return fromContent(pkgPath, func() (*types.Package, error) { return ei.source(ctx, pkgPath, view, imp) })
	}
	imp.checkRoot = func(ctx context.Context, pkgPath string, with types.ImporterFrom) (*types.Package, bool, error) {
		if _, unsaved := ei.affected(pkgPath); !unsaved && !routes.covers(pkgPath) {
			return nil, false, nil
		}
		return fromContent(pkgPath, func() (*types.Package, error) { return ei.checkSource(ctx, pkgPath, with) })
	}
	imp.importsRoot = func(pkgPath, target string) bool {
		return imports(ei.graphSrc.Snapshot(), pkgPath, target)
	}
	return imp
}

// decodeRoot resolves pkgPath's already-persisted export data from the
// facts index (ei.rootExport.blob), decoding it into target — the pair the
// same recheck's base importer decodes every non-root import into, so a
// package a root import re-exports and a non-root import also reaches keeps
// a single *types.Package identity regardless of which tier resolved it
// first, even if ei.depCache replaces its pair meanwhile. ok is false
// whenever
// rootExport.blob itself reports ok=false, or the blob it did return fails
// to decode (e.g. a schema mismatch from an index built by an older
// golance) — either way the caller falls back to a full check via
// fallback.GetPackage, never to an error.
//
// Every recheck of an open file asks for all of its imports again, and
// validating a blob against the index costs far more than the recheck
// itself, so a result is reused while everything it was derived from is
// unchanged (see rootDecode).
func (ei *engineImporter) decodeRoot(ctx context.Context, pkgPath string, target decodeTarget) (*types.Package, bool) {
	idx := ei.rootExport.idx()
	if idx == nil {
		return nil, false
	}
	dir, _, ok := ei.graphSrc.PackageDir(pkgPath)
	if !ok {
		return nil, false
	}
	if _, stale := ei.affected(pkgPath); stale {
		return nil, false
	}
	now := rootDecode{db: idx.db, snap: ei.graphSrc.Snapshot(), cache: target.cache}
	if pkg, ok := ei.decodedRoot(pkgPath, now); ok {
		return pkg, true
	}
	// Stamped before the blob is validated, so that a write racing the
	// validation is noticed by the next call.
	stamps, stamped := packageStamps(dir)
	data, ok := ei.rootExport.blob(ctx, pkgPath)
	if !ok {
		return nil, false
	}
	ei.preloadLocalDeps(pkgPath, ei.depCache.importerInto(target))
	pkg, err := typecheck.ReadExport(data, target.fset, pkgPath, target.cache)
	if err != nil {
		return nil, false
	}
	if stamped {
		now.stamps, now.pkg = stamps, pkg
		ei.mu.Lock()
		if ei.decoded == nil {
			ei.decoded = make(map[string]rootDecode)
		}
		// An entry of another cache cannot be reused and would keep that
		// cache alive.
		maps.DeleteFunc(ei.decoded, func(_ string, memo rootDecode) bool { return memo.cache != now.cache })
		ei.decoded[pkgPath] = now
		ei.mu.Unlock()
	}
	return pkg, true
}

// decodedRoot returns the memoized decode of pkgPath if it was derived from
// now's database, snapshot and cache and the package's files are unchanged.
func (ei *engineImporter) decodedRoot(pkgPath string, now rootDecode) (*types.Package, bool) {
	ei.mu.Lock()
	memo, ok := ei.decoded[pkgPath]
	ei.mu.Unlock()
	if !ok || memo.db != now.db || memo.snap != now.snap || memo.cache != now.cache {
		return nil, false
	}
	if slices.ContainsFunc(memo.stamps, func(s fileStamp) bool { return !s.unchanged() }) {
		return nil, false
	}
	return memo.pkg, true
}

// rootAwareImporter is a types.ImporterFrom that resolves a ROOT package
// import through decodeRoot (the facts index's own persisted export data,
// see engineImporter's own doc) first, then getRoot (fallback's own small,
// SEPARATE check.Engine cache, i.e. check.Engine.GetPackage on the
// dedicated Engine engineImporter.fallback names — never the Engine this
// importer itself feeds, see engineImporter's own doc for why) for whatever
// decodeRoot could not answer, before ever falling through to base — the
// ordinary export-data-decoding importer depCacheHolder produces, which for
// a ROOT pkgPath answers only via depCache's non-persistent depexport.Cache
// fallback — the pre-fix cost this two-tier ordering exists to avoid. A
// path neither decodeRoot nor getRoot can resolve (e.g. ctx canceled, or
// the package is not one fallback's own SnapshotSource knows by import
// path) falls back to base rather than failing outright: base's own
// depexport-backed resolution still answers a root pkgPath correctly, just
// at the pre-fix cost, so this never introduces a new failure mode, only a
// slower fallback for a case neither faster tier could already serve.
//
// Import identity across a single type-check is preserved regardless of
// which of the three tiers resolves a given root import: decodeRoot decodes
// into depCache's own (fset, cache) pair, the identical pair base itself
// resolves every non-root import against (see engineImporter.decodeRoot's
// own doc — gcexportdata's shared imports map keeps a package referenced
// from two different decodes, in either order, pointer-identical); getRoot's
// own content-hash cache (fallback's, entirely independent of depCache's and
// of the Engine this importer feeds) always returns the same *CheckedPackage
// (and so the same *types.Package) for a given unit until its content
// changes, so two packages importing the same root dependency — within the
// same recheck or a different one — see pointer-identical *types.Package
// values there too, exactly as go/types requires WITHIN one recheck's own
// resolution (identity is not, and need not be, shared between a package
// resolved here via fallback and that same package later resolved directly
// by engine's own Get, e.g. once the user opens its file — those are
// separate checks against separate Engines, and go/types never compares
// object identity across two unrelated Check calls).
//
// Recursion safety: getRoot recursively calls back into fallback while this
// importer is itself running inside another recheck — on either engine or
// fallback itself, since both share this exact importer (see setWorkspace's
// own construction). That recursive call only ever joins or starts a flight
// for the imported package's own unit — never the caller's — and never
// holds any lock across its own blocking wait (see check.Engine.GetPackage's
// doc), so it cannot deadlock against the recheck that triggered it. Go
// itself forbids import cycles, so the package graph reachable this way is
// always a DAG: a recursive getRoot call can never, even transitively, need
// to resolve back to the unit that started it. decodeRoot carries no such
// recursion at all — it never calls back into an Engine, only into the
// facts index and depCache's own decode cache.
type rootAwareImporter struct {
	ctx        context.Context
	base       types.ImporterFrom
	isRoot     func(pkgPath string) bool
	getRoot    func(ctx context.Context, pkgPath string) (*check.CheckedPackage, error)
	decodeRoot func(ctx context.Context, pkgPath string) (*types.Package, bool)
	// sourceRoot, if set, answers for a root package whose export data
	// unsaved edits have made out of date, see engineImporter.affected, or is
	// not to be decoded, see sourceRoutes.
	sourceRoot func(ctx context.Context, pkgPath string) (pkg *types.Package, handled bool, err error)
	// checkRoot is sourceRoot resolving imports through with and remembering
	// nothing, and rootBlob returns the export data decodeRoot decodes; see
	// With.
	checkRoot func(ctx context.Context, pkgPath string, with types.ImporterFrom) (pkg *types.Package, handled bool, err error)
	rootBlob  func(ctx context.Context, pkgPath string) ([]byte, bool)
	// importsRoot, set with checkRoot, reports whether a package imports
	// another, directly or not, outside its tests.
	importsRoot func(pkgPath, target string) bool
	// partial is set once getRoot answers with a partial package.
	partial bool
}

// Partial reports whether an import, or a package imported through getRoot,
// was left incomplete for now.
func (r *rootAwareImporter) Partial() bool { return r.partial || isPartial(r.base) }

// FileSet returns the set holding the positions of what base decodes, into
// whose cache root packages are decoded too, nil if base does not tell.
func (r *rootAwareImporter) FileSet() *token.FileSet {
	if d, ok := r.base.(interface{ FileSet() *token.FileSet }); ok {
		return d.FileSet()
	}
	return nil
}

// Decoded reports whether pkg was decoded into base's cache.
func (r *rootAwareImporter) Decoded(pkg *types.Package) bool {
	d, ok := r.base.(interface{ Decoded(pkg *types.Package) bool })
	return ok && d.Decoded(pkg)
}

// Import implements types.Importer.
func (r *rootAwareImporter) Import(path string) (*types.Package, error) {
	return r.ImportFrom(path, "", 0)
}

// Prefetch prepares the dependency imports among paths ahead of the
// ImportFrom calls (see base's own Prefetch); root packages are resolved by
// their own tiers, and prefetched only for a base that has those too.
func (r *rootAwareImporter) Prefetch(ctx context.Context, paths []string) {
	p, ok := r.base.(interface {
		Prefetch(ctx context.Context, paths []string)
	})
	if !ok {
		return
	}
	roots := false
	if b, ok := r.base.(interface{ prefetchesRoots() bool }); ok {
		roots = b.prefetchesRoots()
	}
	var wanted []string
	for _, path := range paths {
		if roots || !r.isRoot(path) {
			wanted = append(wanted, path)
		}
	}
	p.Prefetch(ctx, wanted)
}

// ImportFrom implements types.ImporterFrom.
func (r *rootAwareImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if r.isRoot(path) {
		if pkg, resolved, err := r.importRoot(path); resolved {
			return pkg, err
		}
	}
	return r.base.ImportFrom(path, dir, mode)
}

// importRoot resolves the root package path through the tiers above base.
// resolved is false if none of them could, leaving it to base.
func (r *rootAwareImporter) importRoot(path string) (pkg *types.Package, resolved bool, err error) {
	if r.sourceRoot != nil {
		if pkg, handled, err := r.sourceRoot(r.ctx, path); handled {
			return pkg, true, err
		}
	}
	if pkg, ok := r.decodeRoot(r.ctx, path); ok {
		return pkg, true, nil
	}
	cp, err := r.getRoot(r.ctx, path)
	if err == nil {
		r.partial = r.partial || cp.Partial()
		return cp.Package(), true, nil
	}
	// base would go round the cycle again, from the sources on disk.
	if errors.Is(err, check.ErrImportCycle) {
		return nil, true, err
	}
	// A canceled recheck must not go on to base's far slower from-source
	// resolution of a root package.
	if err := r.ctx.Err(); err != nil {
		return nil, true, err
	}
	return nil, false, nil
}
