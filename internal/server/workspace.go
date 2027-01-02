package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/depindex"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// maxDepCacheBytes bounds depCache's decode cache, measured by
// typecheck.Cache's own naive byte estimate (the sum of serialized
// export-data blob sizes, see typecheck.Cache.Bytes) before it is discarded
// and replaced with an empty one. v0.1 has no precise heap accounting for
// decoded *types.Package values, so this is deliberately a coarse,
// whole-cache eviction rather than a per-package LRU.
//
// This must stay a generous, blob-byte cap: scaling the comparison up to
// approximate the larger live *types.Package heap those blobs decode into
// (as an earlier revision briefly did) shrinks the effective threshold to a
// fraction of what maxDepCacheBytes's own name promises, evicting mid-check
// and forcing every subsequent recheck to redecode a dependency closure that
// would otherwise stay resident — see exportDecodeCap's identical tradeoff
// in internal/depcheck/export.go, whose own doc has the full reasoning
// (this holder's eviction only ever fires between checks, at importer()'s
// own call boundary, so it cannot corrupt a single check's own in-flight
// resolution the way exportResolver's per-decode eviction could; it is
// still wasteful thrashing to shrink the cap here for the same reason). The
// cold-start server-RSS blowup that motivated scaling by a decoded-heap
// multiplier in the first place is bounded by the cold-index gate (see
// importer's coldGateSource), not by shrinking this cache's cap.
// A var, not a const, purely as a test seam: TestDepCacheHolder_Importer_
// EvictsWholeCacheOncePastByteCap (workspace_test.go) lowers it for the
// length of one test rather than generating fixture export data anywhere
// near the real 512MiB default, which no production code path ever
// mutates.
var maxDepCacheBytes int64 = 512 * 1024 * 1024 // 512MiB blob-byte cap

// depCacheHolder owns the persistent typecheck.Cache the check engine's
// dependency importer decodes into across many rechecks, plus the single
// *token.FileSet it is tied to (see typecheck.Cache's doc: a Cache and the
// fset it was decoded into must be discarded together, never
// independently). exports resolves external-module and stdlib export data
// by declaration-only source-checking it (internal/depexport.Cache — see
// its package doc for what replaced typecheck.ExportFileSource/`go list
// -export`); those are treated as immutable for the life of a workspace,
// since any change to them implies a go.mod/go.sum change, which already
// triggers a full setWorkspace (and so a fresh depCacheHolder) via
// revalidateGraph. provider and exportProvider are this same workspace's
// two depcheck.Provider instances (see ensureDepProvider's doc for why
// export-data production needs its OWN, decode-disabled Provider rather
// than sharing depProvider's), kept here only so invalidate can drop a
// changed package from both (see its own doc) — neither is otherwise used
// for resolution here, exports already wraps exportProvider for that.
type depCacheHolder struct {
	exports        typecheck.ExportSource
	provider       *depcheck.Provider
	exportProvider *depcheck.Provider
	// indexReady reports whether the facts index is currently open — false
	// for the whole span of a cold index build (see importer's own doc for
	// why this gates which ExportSource tier importer resolves through).
	// Always non-nil in production (setWorkspace supplies s.idx.Load()!=nil);
	// a nil value would panic on the first importer() call, exactly like any
	// other unset required constructor argument.
	indexReady func() bool
	// gaveUp, if set, reports that no index is going to be ready, which lifts
	// the gate (see importer).
	gaveUp func() bool
	// onReplace, if set, is called after cache has been replaced, with mu
	// released. Set it before the holder is used.
	onReplace func()
	// cold, if set, resolves imports while an index build is under way. Set
	// it before the holder is used.
	cold *coldImports

	mu    sync.Mutex
	fset  *token.FileSet
	cache *typecheck.Cache
	// fromClosure says that a check has been handed a closure.
	fromClosure bool
}

func newDepCacheHolder(exports typecheck.ExportSource, provider, exportProvider *depcheck.Provider, indexReady func() bool) *depCacheHolder {
	return &depCacheHolder{
		exports: exports, provider: provider, exportProvider: exportProvider, indexReady: indexReady,
		fset: token.NewFileSet(), cache: typecheck.NewCache(),
	}
}

// coldExportSource is the additional capability internal/depexport.Cache
// offers beyond typecheck.ExportSource: resolving a pkgPath from ONLY
// already-persisted data, reporting ok=false rather than ever running an
// expensive, recursive from-source check when nothing is cached yet (see
// depexport.Cache.ExportDataFromCache's own doc). importer's cold-build gate
// type-asserts d.exports against this rather than requiring it structurally,
// the same optional-capability idiom internal/check.openChecker/dirLister
// already use: a depCacheHolder built in a test with a plain ExportSource
// stub that does not implement it simply never gates, resolving through
// exports directly regardless of indexReady — unchanged pre-gate behavior.
type coldExportSource interface {
	ExportDataFromCache(pkgPath string) (data []byte, ok bool, err error)
}

// coldGateSource adapts a coldExportSource into a typecheck.ExportSource
// that answers only from already-persisted data, standing in for the
// ordinary, possibly-source-checking exports value while a cold index build
// is in progress (see importer's own doc).
type coldGateSource struct{ src coldExportSource }

func (g coldGateSource) ExportData(pkgPath string) ([]byte, bool, error) {
	data, ok, err := g.src.ExportDataFromCache(pkgPath)
	if err != nil || ok {
		return data, ok, err
	}
	// Not a failure: the build still running will persist it.
	return nil, false, fmt.Errorf("%w: %s", errColdGate, pkgPath)
}

// coldGateMissMarker is the text of errColdGate.
const coldGateMissMarker = "golance: dependency export data not indexed yet (cold build in progress)"

// errColdGate marks an import left unresolved only because there is no index
// yet.
var errColdGate = errors.New(coldGateMissMarker)

// gatedImporter is the importer of the time without an index. It records
// whether the gate left an import unresolved, which makes the check partial
// (see check.CheckedPackage.Partial).
type gatedImporter struct {
	*typecheck.Importer
	partial bool
}

// Import implements types.Importer.
func (g *gatedImporter) Import(path string) (*types.Package, error) { return g.ImportFrom(path, "", 0) }

// ImportFrom implements types.ImporterFrom.
func (g *gatedImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	pkg, err := g.Importer.ImportFrom(path, dir, mode)
	g.partial = g.partial || errors.Is(err, errColdGate)
	return pkg, err
}

// Partial reports whether the gate left an import unresolved.
func (g *gatedImporter) Partial() bool { return g.partial }

// isPartial reports whether imp left an import unresolved for now.
func isPartial(imp types.ImporterFrom) bool {
	p, ok := imp.(interface{ Partial() bool })
	return ok && p.Partial()
}

// importer returns a types.ImporterFrom decoding into d's current
// (fset, cache) pair, first swapping in a fresh, empty pair if the current
// one has grown past maxDepCacheBytes (see its own doc).
//
// While the facts index is not yet ready (d.indexReady() is false — a cold
// index build still running, the same window the indexer subprocess is
// already type-checking this workspace's entire dependency closure in),
// the returned importer resolves an uncached import through
// coldGateSource instead of d.exports directly: a CAS hit still answers
// immediately, but a miss reports "no data" rather than falling through to
// depexport.Cache.checkAndPersist's from-source check, which recursively
// re-type-checks pkgPath's whole transitive closure — duplicating, IN THE
// SERVER PROCESS, work the indexer subprocess already does, and the
// confirmed cause of a multi-GB server heap on a large monorepo's cold
// start (see this package's own cold-start RSS investigation notes). go/
// types tolerates an ImporterFrom reporting an import as unresolved: it
// records a "could not import" error for that identifier and keeps
// checking the rest of the file, so a package with an unresolved dependency
// during a cold build still gets a usable (if partial) CheckedPackage —
// same-package/local definitions are unaffected. Once d.indexReady()
// reports true, the very next importer() call (the next recheck) resolves
// every import fully again. So it does once d.gaveUp reports that no index is
// coming: nothing duplicates the work then, and a check must not stay partial
// for good.
func (d *depCacheHolder) importer() types.ImporterFrom {
	ready := d.indexReady() // may wait, so not under d.mu
	replaced := false
	// Deferred first, so that it runs with d.mu released.
	defer func() {
		if replaced {
			d.notifyReplaced()
		}
	}()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cache.Bytes() > maxDepCacheBytes {
		d.fset = token.NewFileSet()
		d.cache = typecheck.NewCache()
		replaced = true
	}
	if !ready && (d.gaveUp == nil || !d.gaveUp()) {
		if closure := d.cold.current(); closure != nil {
			d.fromClosure = true
			return &closureImporter{closure: closure}
		}
		if cold, ok := d.exports.(coldExportSource); ok {
			return &gatedImporter{Importer: typecheck.NewImporter(d.fset, nil, coldGateSource{cold}, d.cache)}
		}
	}
	return typecheck.NewImporter(d.fset, nil, d.exports, d.cache)
}

// reset unconditionally swaps in a fresh, empty (fset, cache) pair, the same
// swap importer() itself performs once d.cache grows past maxDepCacheBytes,
// discarding every decoded *types.Package (and cached decode failure) d
// currently holds. Unlike invalidate, which drops a known set of import
// paths, this is for a caller that cannot name which paths went stale — see
// (*Server).discardStaleDepCache's own doc for the one such caller
// (openIndexAfterBuild's rebuild path, via runIndexBuild). Safe to call
// concurrently with importer()/decodeTarget/invalidate: all four take d.mu.
// Mutates d in place rather than replacing it, so every existing holder of
// *d (engineImporter.depCache, baked into ws.engine's and ws.rootFallback's
// own Importer closures at setWorkspace construction time) observes the
// fresh pair on its very next call without needing ws itself to be
// reinstalled.
func (d *depCacheHolder) reset() {
	d.mu.Lock()
	d.fset = token.NewFileSet()
	d.cache = typecheck.NewCache()
	d.fromClosure = false
	d.mu.Unlock()
	d.cold.drop()
	d.notifyReplaced()
}

// notifyReplaced calls onReplace after d.cache has been replaced.
func (d *depCacheHolder) notifyReplaced() {
	if d.onReplace != nil {
		d.onReplace()
	}
}

// FileSet returns the *token.FileSet dependency export data is currently
// decoded into (see importer). Its positions are only meaningful against a
// *types.Package decoded by the same (fset, cache) pair still current when
// the caller reads them: a concurrent recheck that pushes d past
// maxDepCacheBytes swaps in a fresh pair, after which an older decode's
// positions belong to neither the new fset this returns nor any fset the
// caller still has a reference to. That window is narrow in practice
// (512MiB of decoded export data) relative to how soon after a check a
// caller reads cp's objects, and accepted for the same reason importer's
// own eviction is.
func (d *depCacheHolder) FileSet() *token.FileSet {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fset
}

// invalidate replaces d.cache with typecheck.Cache.Invalidate(pkgPaths)'s
// result (see its own doc: this also drops every entry that refers to one of
// pkgPaths, directly or through another dropped entry) and drops pkgPaths
// from d.provider's and d.exportProvider's own LRUs (see
// depcheck.Provider.Delete's doc for why a workspace package can be cached
// there too — either Provider's recursive import resolution can reach one),
// so the next recheck that imports any of them re-decodes fresh export data
// instead of reusing a now-possibly-stale *types.Package. d.fset is left as
// is: the result stays paired with it, and every surviving entry's positions
// already live there.
func (d *depCacheHolder) invalidate(pkgPaths []string) {
	d.mu.Lock()
	old := d.cache
	d.cache = d.cache.Invalidate(pkgPaths)
	replaced := d.cache != old
	d.mu.Unlock()
	d.cold.drop()
	d.provider.Delete(pkgPaths...)
	d.exportProvider.Delete(pkgPaths...)
	if replaced {
		d.notifyReplaced()
	}
}

// discardStaleDepCache drops every decoded *types.Package the current
// workspace's depCache holds (depCacheHolder.reset), for a caller — only
// runIndexBuild, gated by shouldDiscardDepCache — that just installed a
// freshly rebuilt facts index without any way to name which root packages'
// export data actually changed: unlike the targeted-repair path
// (repairIndexPackagesLocked's own per-package reindex calls, each ending
// in depCache.invalidate(changed)) and the setWorkspace graph-reload path
// (changedExportSet's GoFiles-diff), a full index rebuild's indexer
// subprocess reports only PROGRESS/STATS on stdout, never a changed-package
// list (see indexer.go's own build contract) — so there is no narrower
// invalidation possible here, only this coarse, whole-cache discard. A
// no-op if no workspace is installed (Stop raced this, or this session
// never got past its initial graph load).
func (s *Server) discardStaleDepCache() {
	s.unsaved.reset()
	if ws := s.workspace(); ws != nil {
		ws.depCache.reset()
	}
}

// depMetadataSource lets providers follow graph changes while queries are in flight.
type depMetadataSource struct {
	snap atomic.Pointer[graph.Snapshot]
}

// retarget points d at snap, so every subsequent Package call resolves
// against it instead of whatever snapshot was current before.
func (d *depMetadataSource) retarget(snap *graph.Snapshot) { d.snap.Store(snap) }

// Package implements depcheck.MetadataSource against d's current snapshot.
func (d *depMetadataSource) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	snap := d.snap.Load()
	if snap == nil {
		return "", nil, nil, false
	}
	return depcheck.NewGraphMetadataSource(snap).Package(pkgPath)
}

// IsWorkspace reports whether pkgPath is one of the current snapshot's
// workspace packages (see depcheck.GraphMetadataSource.IsWorkspace).
func (d *depMetadataSource) IsWorkspace(pkgPath string) bool {
	snap := d.snap.Load()
	return snap == nil || depcheck.NewGraphMetadataSource(snap).IsWorkspace(pkgPath)
}

// depsKey identifies the non-workspace files and configuration a provider
// checks. A module version change moves its files to a different directory.
func depsKey(snap *graph.Snapshot) string {
	paths := make([]string, 0, len(snap.Packages))
	for path, pkg := range snap.Packages {
		if pkg.Root {
			continue
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)

	h := sha256.New()
	// The same files type-check differently under another configuration.
	_, _ = h.Write([]byte(snap.BuildFingerprint()))
	_, _ = h.Write([]byte{'\n'})
	for _, path := range paths {
		pkg := snap.Packages[path]
		_, _ = h.Write([]byte(path))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(pkg.Dir))
		_, _ = h.Write([]byte{0})
		files := append([]string(nil), pkg.GoFiles...)
		sort.Strings(files)
		for _, f := range files {
			_, _ = h.Write([]byte(f))
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte{'\n'})
	}
	return string(h.Sum(nil))
}

// dependencyProviders belongs to one workspace. Its pointers can be shared
// across graph updates, but a resolver always reads them from the same copy.
type dependencyProviders struct {
	depKey            string
	depSource         *depMetadataSource
	depProvider       *depcheck.Provider
	depExportProvider *depcheck.Provider
	depExports        *depexport.Cache
	depMethodSets     *depindex.Lazy
}

// ensureDepProvider reuses checked dependencies when only workspace files changed.
func (s *Server) ensureDepProvider(old *workspace, snap *graph.Snapshot) dependencyProviders {
	key := depsKey(snap)
	if old != nil && old.depKey == key && old.snap.Dir() == snap.Dir() {
		old.depSource.retarget(snap)
		return old.dependencyProviders
	}

	src := &depMetadataSource{}
	src.retarget(snap)
	opts := depcheck.Options{
		Cap:  depcheck.RecommendedCap(nonRootPackageCount(snap), s.resolvedIndexJobs()),
		Arch: snap.BuildContext().GOARCH,
	}
	// Only navigation may decode cached exports. Re-exporting a mix of decoded
	// and source-checked types can give one import path two package identities.
	navigation := depcheck.NewProvider(src, opts)
	exporter := depcheck.NewProvider(src, opts)
	env := snap.LoadOptions().Env
	exports := depexport.NewCache(s.depExportCAS, src, exporter, depexport.Options{
		BuildFlagsFingerprint: snap.BuildFingerprint(),
		GOROOT:                env["GOROOT"],
		GOModCache:            env["GOMODCACHE"],
	})
	exports.PreferUnsaved(s.unsavedContent)
	navigation.SetExportSource(exports)
	return dependencyProviders{
		depKey: key, depSource: src, depProvider: navigation,
		depExportProvider: exporter, depExports: exports,
		depMethodSets: depindex.NewLazy(snap, os.ReadFile),
	}
}

// resolvedIndexJobs returns s.opts.IndexJobs, or NumCPU/2 when it is <= 0
// ("automatic"): the concurrency input ensureDepProvider's
// depcheck.RecommendedCap call sizes its cap from. Unlike
// index.Options.Parallelism's default it does not follow GOMAXPROCS, as a
// smaller cap on the live session's depProvider thrashes.
func (s *Server) resolvedIndexJobs() int {
	if s.opts.IndexJobs > 0 {
		return s.opts.IndexJobs
	}
	return max(1, runtime.NumCPU()/2)
}

// nonRootPackageCount returns the number of non-root (stdlib/module-cache)
// packages in snap — the sizing input for depcheck.RecommendedCap (see
// ensureDepProvider's use).
func nonRootPackageCount(snap *graph.Snapshot) int {
	n := 0
	for _, pkg := range snap.Packages {
		if !pkg.Root {
			n++
		}
	}
	return n
}

// changedExportSet returns every package path in snap whose cached
// dependency export data (ws.depCache, keyed by import path) setWorkspace's
// reuse path can no longer trust, for depCache.invalidate to drop before
// the reused engine's next recheck of anything importing them. A package
// qualifies by having a different GoFiles set between old and snap — a file
// created or deleted in its directory, the only way needsGraphReload
// triggers a setWorkspace call without a go.mod/go.sum change (see
// setWorkspace's own doc for why a content-only edit is excluded) — or by
// having disappeared from snap entirely (removed from the workspace, e.g.
// its directory deleted). Each such package is expanded through the
// reverse-dependency closure of BOTH snap and old (Snapshot.ClosureUnits),
// each guarded by an existence check in that snapshot before the call:
// snap's closure catches every current importer of the change, and old's
// catches an importer snap no longer even has a node for (itself removed
// in the same reload, e.g. a package's only importer deleted alongside
// it) — either alone can miss an importer the other still knows about.
// Mirrors index.ReindexPackages's own reverse-closure invalidation
// (internal/index/reindex.go's Affected), driven here off a
// GoFiles diff across two snapshots rather than off one caller-supplied
// changed package.
//
// A ForTest-tagged entry (graph.Package.ForTest != "") is skipped in both
// snapshots, the same exclusion graph.Snapshot.PackageOfDir applies: it is a
// synthesized
// test-only node — most commonly an external "_test" package — that no
// real import path ever imports (see externalTestPkgPathMarker), so its
// own GoFiles changing implies nothing about any dependency importer's
// cached export data; the on-disk file change it reflects is already
// covered by the base package sharing its directory.
func changedExportSet(old, snap *graph.Snapshot) []string {
	changed := make(map[string]bool)
	for path, pkg := range snap.Packages {
		if pkg.ForTest != "" {
			continue
		}
		oldPkg, ok := old.Package(path)
		if !ok || !sameGoFiles(oldPkg.GoFiles, pkg.GoFiles) {
			changed[path] = true
		}
	}
	for path, pkg := range old.Packages {
		if pkg.ForTest != "" {
			continue
		}
		if _, ok := snap.Package(path); !ok {
			changed[path] = true
		}
	}

	set := make(map[string]bool, len(changed))
	for path := range changed {
		if _, ok := snap.Package(path); ok {
			for _, dep := range snap.ClosureUnits(path) {
				set[dep] = true
			}
		}
		if _, ok := old.Package(path); ok {
			for _, dep := range old.ClosureUnits(path) {
				set[dep] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for path := range set {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// sameGoFiles reports whether a and b list the same GoFiles, order
// insensitive: go/packages makes no ordering guarantee across two separate
// Load calls over unchanged on-disk content, so a naive index comparison
// would report a spurious difference on every reload. In practice,
// graph.Load produces deterministic ordering, so an unchanged package's two
// listings compare equal elementwise without either allocating; the sorted
// comparison below only runs as a fallback for the rare package whose order
// did shift between loads.
func sameGoFiles(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ordered := true
	for i := range a {
		if a[i] != b[i] {
			ordered = false
			break
		}
	}
	if ordered {
		return true
	}

	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

// setWorkspace installs snap and refreshes the resolver of any open index.
// Reloading the same root and dependencies keeps the engines warm. Each check
// validates its own files, but changes in imported packages need explicit
// invalidation through changedExportSet.
func (s *Server) setWorkspace(root string, snap *graph.Snapshot) {
	s.setWorkspaceMu.Lock()

	// The views are of the graph being replaced.
	s.platforms.drop()
	old := s.ws.Load()
	snap = s.editor.apply(snap)
	providers := s.ensureDepProvider(old, snap)
	reuse := old != nil && old.root == root && old.depProvider == providers.depProvider

	var (
		graphSrc     *check.GraphSource
		depCache     *depCacheHolder
		engine       *check.Engine
		rootFallback *check.Engine
		imports      check.Importer
		// changed holds the packages a reused engine may hold checks
		// against an earlier state of.
		changed []string
	)
	if reuse {
		graphSrc = old.graphSrc
		graphSrc.Retarget(snap)
		depCache = old.depCache
		changed = changedExportSet(old.snap, snap)
		depCache.invalidate(changed)
		engine = old.engine
		rootFallback = old.rootFallback
		imports = old.imports
	} else {
		graphSrc = check.NewGraphSource(snap, s.overlay)
		depCache = newDepCacheHolder(providers.depExports, providers.depProvider, providers.depExportProvider, func() bool {
			// The wait has no request to end it, and needs none: the open
			// of an index ends by itself.
			_, idx, _ := s.view(context.Background(), needOpened)
			return idx != nil
		})
		depCache.gaveUp = func() bool { return s.status.state() == indexNone }
		depCache.cold = &coldImports{exports: providers.depExports, building: s.answeringCold}
		// rootExport resolves a ROOT package's already-persisted export data
		// straight from the facts index (see its own doc): built once here,
		// bound to graphSrc and to a closure reading s.idx live, so it stays
		// correct across every later setWorkspace reuse and index (re)open
		// without needing its own retargeting — see newRootExportSource's
		// doc for why.
		rootExport := newRootExportSource(graphSrc, s.overlay, func() *indexState { return s.idx.Load() }, RelativeIndexPaths(root))
		rootExport.outOfDate = s.recordOutOfDate
		// engine's own dependency Importer is engineImporter, not
		// depCache.importer directly: it resolves a ROOT-package import
		// through the facts index's own persisted export data first
		// (decodeRoot), falling back to rootFallback's own small Get/commit
		// cache only for whatever decodeRoot could not answer — never to
		// engine's own cache (see rootFallback's own doc just below for
		// why). ei.fallback is set right after check.New(rootFallback's
		// constructor call) returns, since check.New needs ei.importer
		// before the Engine it feeds exists; check.New never calls it
		// synchronously, only later during an actual recheck, so this
		// two-phase ordering is safe — mirrors engine's own identical
		// bootstrap just below.
		ei := &engineImporter{depCache: depCache, graphSrc: graphSrc, rootExport: rootExport, unsaved: s.unsaved, pending: &s.status, goVersion: s.moduleVersions.GoVersion}
		imports = ei.importer
		engine = check.New(graphSrc, s.overlay, ei.importer, check.Options{
			OnResult:       s.publishDiagnostics,
			PartialExpired: s.gateLifted,
			GoVersion:      s.moduleVersions.GoVersion,
			Arch:           snap.BuildContext().GOARCH,
			Logf:           s.logger.Printf,
			Imports:        s.importHooks(),
			Declaring:      graphSrc.DeclaringPath,
		})
		engine.SetTrace(s.debugLog())
		// rootFallback checks the root packages that decodeRoot cannot answer:
		// not indexed yet, unsaved or stale. It is apart from engine, whose
		// cache holds what the editor has open: sharing it would evict those,
		// and sizing it to the workspace instead took 10-25GB of memory on a
		// large monorepo. It keeps the default size for the same reason, at the
		// price of rechecking when many roots are stale at once. It imports
		// through ei.importer too, so a stale root importing another stays in
		// it (see check.Engine.GetPackage on why that recursion is safe).
		rootFallback = check.New(graphSrc, s.overlay, ei.importer, check.Options{
			PartialExpired: s.gateLifted,
			GoVersion:      s.moduleVersions.GoVersion,
			Arch:           snap.BuildContext().GOARCH,
			Logf:           s.logger.Printf,
			Imports:        s.importHooks(),
			Declaring:      graphSrc.DeclaringPath,
		})
		ei.fallback = rootFallback
		// What rootFallback checked holds types of the cache it was checked
		// against, which a replaced one no longer agrees with.
		depCache.onReplace = rootFallback.ForgetAll
		// Retire, not Stop, the outgoing engine: a background recheck queued
		// or running on it (e.g. requested by a handleDidChange that
		// captured the old workspace microseconds before this swap) could
		// otherwise still publish diagnostics computed against the
		// now-discarded import graph — Retire's cancellation and OnResult
		// suppression (see its own doc) prevent exactly that. Unlike Stop, Retire does not cancel the engine's
		// own lifecycle ctx, so a request-driven Get flight already in
		// progress against the old engine (e.g. a hover the user
		// triggered microseconds before this reload) keeps running to
		// completion and its waiter gets the real result instead of
		// ctx.Err(). The outgoing rootFallback gets the identical Retire
		// treatment: it never publishes (its own Options.OnResult is nil,
		// so Retire's publish suppression is a no-op for it), but a
		// GetPackage flight already in flight against it deserves the same
		// run-to-completion guarantee engine's own in-flight Get gets.
		if old != nil {
			s.analyzers.reset()
			old.engine.Retire()
			old.rootFallback.Retire()
		}
	}
	replaced := old != nil && !reuse

	pkgNameIndex := buildPkgNameIndex(snap)

	newWS := &workspace{
		root: root, snap: snap, graphSrc: graphSrc, engine: engine, rootFallback: rootFallback,
		depCache: depCache, dependencyProviders: providers, pkgNameIndex: pkgNameIndex,
		imports: imports, dependencies: &dependencyCache{},
	}
	s.ws.Store(newWS)
	// Ends the waits for the workspace, and makes a failure recorded before
	// moot: requests stop reporting it and go.mod changes go back to the
	// ordinary reload path.
	s.status.loaded()
	// A no-op past the workspace's first install: handleDidOpen only ever
	// queues a path via markPendingOpen while s.workspace() is nil, so
	// nothing is pending here again once it is not.
	s.drainPendingOpens(newWS)
	if reuse {
		// Nothing else tells a check of what imports a package that is gone.
		engine.InvalidateDependency(closureDirs(newWS, changed))
		s.recheckNewlyCovered(old, newWS)
	}
	if replaced {
		s.recheckOpenFiles(newWS)
	}

	s.refreshIndexResolver(newWS, s.idx.Load())

	s.refreshOnWorkspaceReady()
	s.scheduleModuleDiagnostics()

	// Last, as it reads files: nothing above may wait for it.
	s.warnNewerGo(root, snap)
	s.setWorkspaceMu.Unlock()

	// Imports edited during the load must be visible before queries stop
	// waiting for the index to open. editorChanged takes setWorkspaceMu.
	s.editorChanged(s.overlay.OpenFiles()...)
}

// refreshIndexResolver updates an open index without reviving a database
// that a concurrent rebuild already closed and replaced.
func (s *Server) refreshIndexResolver(ws *workspace, cur *indexState) {
	if cur == nil {
		return
	}
	fresh := &indexState{db: cur.db, cas: cur.cas, resolver: s.newResolver(cur.db, cur.cas, ws)}
	s.idx.CompareAndSwap(cur, fresh)
}

// mainPackage is the name of a command's package, which nothing can import.
const mainPackage = "main"

// buildPkgNameIndex indexes every package in snap by its declared name, for
// unimported-package completion (see workspace.pkgNameIndex's doc). A
// package with no Name (a pre-Name-field on-disk cache — see
// graph.cacheVersion — or a package go/packages could not resolve a name
// for), named "main" (never importable), or ForTest-tagged (a synthesized
// test-only node — e.g. an external "_test" package — never a path
// anything can legitimately import) is skipped; the "main" exclusion
// mirrors gopls's own unimportedPackages, which excludes "main" packages
// from its candidate set the same way.
func buildPkgNameIndex(snap *graph.Snapshot) map[string][]string {
	idx := make(map[string][]string)
	for path, pkg := range snap.Packages {
		if pkg.Name == "" || pkg.Name == mainPackage || pkg.ForTest != "" {
			continue
		}
		idx[pkg.Name] = append(idx[pkg.Name], path)
	}
	for name := range idx {
		sort.Strings(idx[name])
	}
	return idx
}

// refreshOnWorkspaceReady tells a capability-declaring client that
// workspace-wide state it may have cached (inlay hints, semantic tokens,
// code lenses) can now be re-requested, because setWorkspace just installed
// a new snapshot — either the very first one (handleInitialize) or a later
// reload/revalidation (revalidateGraph). Without this, a client that asked
// for inlay hints or semantic tokens before this workspace snapshot existed
// gets one empty answer (see handleInlayHint/semanticCheck's
// ws == nil case) and, per the LSP spec, is not expected to re-request on
// its own — it would otherwise show nothing until an unrelated recheck
// happened to publish diagnostics and fire a refresh first.
//
// Each refresh runs detached via s.rpc.Go (not awaited here), like
// publishDiagnostics's own refresh calls: s.rpc.Request blocks until the
// client responds, and setWorkspace must not block on that, nor is this
// called while holding any lock.
func (s *Server) refreshOnWorkspaceReady() {
	for _, refresh := range s.workspaceReadyRefreshes() {
		s.spawn(refresh)
	}
}

// workspaceReadyRefreshes returns the refresh calls refreshOnWorkspaceReady
// should fire, gated on client capabilities and s.clientInitialized (see its
// doc): nil whenever the client's "initialized" notification has not
// arrived yet, which is always true for the very first setWorkspace call —
// it happens synchronously inside handleInitialize, before the client can
// have sent "initialized" — so that call's own refresh is correctly
// suppressed rather than violating the LSP's server-request ordering rule.
// Split out from refreshOnWorkspaceReady so this gating decision can be
// tested without needing to observe an actual s.rpc.Go dispatch.
func (s *Server) workspaceReadyRefreshes() []func(context.Context) {
	if !s.clientInitialized.Load() {
		return nil
	}
	var refreshes []func(context.Context)
	if s.inlayHintRefreshSupport.Load() {
		refreshes = append(refreshes, s.refreshInlayHints)
	}
	if s.semanticTokensRefreshSupport.Load() {
		refreshes = append(refreshes, s.refreshSemanticTokens)
	}
	if s.codeLensRefreshSupport.Load() {
		refreshes = append(refreshes, s.refreshCodeLens)
	}
	return refreshes
}

// revalidateGraph reloads the import graph from scratch and installs it as
// the current workspace, refreshing the on-disk cache. Used both for a
// stale-cache background revalidation right after initialize and for a
// workspace/didChangeWatchedFiles-triggered reload.
//
// It also revalidates the facts index (s.revalidateIndex) against the
// snapshot it just installed. This is the single choke point closing a gap
// every revalidateGraph caller shared: an earlier revalidateIndex pass —
// notably loadWorkspaceAsync's once-per-session check right after
// initialize — may have run against a since-superseded snapshot, most
// notably the shared graph cache's possibly-wrong one (every worktree of a
// repository reads and writes the same cache file; see graph.Shared and
// loadWorkspaceAsync's own doc for why it is trusted immediately rather
// than waited on), and so could never have scanned a package that
// snapshot did not even list. Revalidating here means neither this
// function's own callers nor any future one needs to separately remember
// to do so; it is cheap whenever nothing is actually stale (see
// index.CompareStale's own doc), so paying for it on every reload —
// not only the one that might have mattered — costs nothing worth
// special-casing around.
func (s *Server) revalidateGraph(opts graph.Options, patterns []string) {
	upTo := s.status.latest()
	switched, ok := s.reloadGraph(opts, patterns)
	if !ok {
		// No comparison follows to read what changed.
		s.status.fail(upTo, everyPackage)
		return
	}
	s.recheckGoVersionChanges()
	if switched {
		s.buildIndex(s.context(), opts.Dir)
		s.refreshOnWorkspaceReady()
	}
	s.recheckGoVersionChanges()
	s.revalidateIndex(s.context(), opts.Dir)
	// What follows from the graph alone may have changed with no unit of the
	// index changing.
	s.publishUnderIndex()
}

// reloadGraph loads opts.Dir's import graph under the current configuration
// and installs it (see installSnapshot for switched). Loads are serialized,
// and one overtaken by a configuration change is redone, so an older
// configuration's result can never be installed over a newer one's.
func (s *Server) reloadGraph(opts graph.Options, patterns []string) (switched, ok bool) {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	for {
		var (
			loadOpts     graph.Options
			loadPatterns []string
			snap         *graph.Snapshot
			err          error
		)
		if !s.runLoad(func(ctx context.Context) {
			loadOpts = s.configured(opts)
			loadPatterns = workspacePatterns(ctx, loadOpts, patterns)
			snap, err = graph.LoadContext(ctx, loadOpts, loadPatterns...)
		}) {
			return false, false
		}
		if err != nil {
			s.loadFailed(loadOpts, err)
			return false, false
		}
		if loadOpts.ConfigKey() != s.desiredConfigKey() && s.config.load.Load() != nil {
			continue
		}
		s.warnIfUntidyGoMod(snap)
		if err := graph.SaveCache(opts.Dir, loadPatterns, loadOpts.BuildFlags, snap); err != nil {
			s.logger.Printf("server: save graph cache: %v", err)
		}
		if ws := s.workspace(); ws != nil {
			snap = snap.Keep(ws.snap)
		}
		// Before the install, which lists what the index may not have yet;
		// revalidateIndex, run next by the caller, answers.
		s.status.ask()
		switched = s.installSnapshot(opts.Dir, snap)
		s.warmSources()
		s.imports.stale()
		s.imports.prime(s.loads.under(s.context()), s.workspace())
		return switched, true
	}
}

// warnIfUntidyGoMod tells the user, once per untidy stretch, that snap was
// loaded through graph.Load's temporary go.mod fallback: navigation works, but
// the user's own go.mod is untouched and real builds still fail until
// `go mod tidy`. A tidy snapshot re-arms the warning for the next time.
//
// Only a snapshot straight from graph.Load can say so (Snapshot.UsedTempModFile
// is never persisted), so one served from the warm graph cache never warns; a
// session that starts on a cache saved from an untidy load stays quiet until
// the next real reload. That is a known limitation: the alternative, caching
// the flag, would warn about a go.mod the user may have fixed since.
func (s *Server) warnIfUntidyGoMod(snap *graph.Snapshot) {
	if !snap.UsedTempModFile {
		s.untidyWarned.Store(false)
		return
	}
	if s.untidyWarned.CompareAndSwap(false, true) {
		s.showMessage(protocol.MessageTypeWarning, "golance: go.mod is not tidy; loaded the workspace using a temporary copy updated as `go mod tidy` would. Run `go mod tidy` to fix builds.")
	}
}

// handleDidChangeWatchedFiles keeps the workspace current when files change
// outside the editor — most notably a `git pull` or branch switch, which a
// client's own file watcher reports the same way it would a save. Two
// change classes are handled differently:
//
//   - go.mod, go.sum, go.work, or go.work.sum changing reloads the import
//     graph unconditionally and immediately, in the background: any of
//     these can change what packages.Load would compute for the whole
//     workspace, and such a change is comparatively rare. One whose content
//     differs from what was last reported also stops the go commands under
//     way, whose work begins again (see graphLoads.stop).
//   - .go files changing (created, edited, or deleted) are first checked
//     against s.watchFP (see watchFingerprints): an event whose path's
//     on-disk (size, mtime) exactly matches what the last real event for it
//     already recorded is a no-op — some clients' watchers periodically
//     re-report unchanged files this way — and is dropped here rather than
//     handed onward. A genuine one is handed to s.watch (see watch.go),
//     which debounces and coalesces them — a `git pull` can touch thousands
//     of files in one burst — into a single revalidateWorkspace pass once
//     things go quiet.
//
// A batch containing both is handled as a go.mod-style reload only: that
// already implies everything a .go-file-driven revalidation would also
// find, so there is nothing left for s.watch to do.
func (s *Server) handleDidChangeWatchedFiles(_ context.Context, params json.RawMessage) error {
	var p protocol.DidChangeWatchedFilesParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	s.watchedFilesChanged(p.Changes)
	return nil
}

// watchedFilesChanged applies the watched-file events that concern s (see
// handleDidChangeWatchedFiles).
func (s *Server) watchedFilesChanged(changes []protocol.FileEvent) {
	var modules bool
	for _, ch := range changes {
		path := ch.URI.FsPath()
		s.symbolsChanged(path)
		if isModuleFile(path) {
			modules = true
			// A report of no change stops nothing, or a load might never end.
			if s.watchFP.changed(path, ch.Type) {
				s.loads.stop()
			}
		}
	}
	if slices.ContainsFunc(changes, func(ch protocol.FileEvent) bool { return s.hasTemplateExtension(ch.URI.FsPath()) }) {
		s.forgetTemplates()
	}
	ws := s.workspace()
	if ws == nil {
		s.retryFailedWorkspaceLoad(changes)
		return
	}
	s.imports.stale()
	if modules {
		s.markChanged(changes)
		// s.rpc.Go, not a raw goroutine: tracks this reload the same way
		// as the server's other detached background work, so Serve's
		// shutdown-time wg.Wait (see Stop's doc) drains it instead of
		// letting quitting the editor right after a go.mod change race
		// an in-flight rebuild.
		s.spawn(func(context.Context) {
			s.revalidateGraph(graph.Options{Dir: ws.root, Offline: s.opts.Offline}, []string{allPackagesPattern})
		})
		return
	}

	sawGoFile := false
	reload := false
	var unlisted []string
	var knownDirs map[string]bool
	for _, ch := range changes {
		path := ch.URI.FsPath()
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		if !s.watchFP.changed(path, ch.Type) {
			// Same (size, mtime) as the last event this path actually acted
			// on: an editor re-reporting a no-op (see watchFingerprints),
			// not a real change. Skip it rather than paying for a
			// workspace-wide revalidateWorkspace pass over nothing.
			continue
		}
		sawGoFile = true
		if s.editor.unlisted(filepath.Dir(path)) {
			unlisted = append(unlisted, path)
			continue
		}
		if knownDirs == nil {
			knownDirs = packageDirs(ws.snap)
		}
		if needsGraphReload(ws, knownDirs, ch) {
			reload = true
			break
		}
	}
	if sawGoFile {
		// Before the pass is under way, which tells which of these changed.
		s.markChanged(changes)
		s.watch.onEvent(ws.root, reload)
	}
	s.editorChanged(unlisted...)
}

// markChanged records as pending, until the revalidation that has to follow
// settles them, the packages of the Go files among changes whose records no
// longer serve their importers.
func (s *Server) markChanged(changes []protocol.FileEvent) {
	paths := make(map[string][]string)
	for _, ch := range changes {
		path := ch.URI.FsPath()
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		if pkgPath, ok := s.pkgPathForFile(path); ok {
			paths[pkgPath] = append(paths[pkgPath], path)
		}
	}
	s.status.wrote(slices.Collect(maps.Keys(paths))...)
	if len(paths) > markCheckLimit {
		s.status.mark(slices.Collect(maps.Keys(paths))...)
		return
	}
	for pkgPath, changed := range paths {
		s.markOutdated(context.Background(), pkgPath, changed...)
	}
}

// retryFailedWorkspaceLoad re-runs the whole initial load (import graph, then
// facts index) when the initial load failed (see failWorkspaceLoad) and
// changes includes a module-structural file: the failure was most likely
// that file's content (e.g. an untidy go.mod), and without a retry the
// session would stay unusable until the editor restarted, since the
// ordinary reload path (revalidateGraph) needs a workspace to reload.
//
// At most one retry runs at a time (s.wsLoadRetrying); an event arriving
// meanwhile is dropped, as the in-flight retry already reads the files as
// they are now. A retry that fails again calls failWorkspaceLoad itself,
// which re-notifies the user.
func (s *Server) retryFailedWorkspaceLoad(changes []protocol.FileEvent) {
	failed := s.status.loadError()
	if failed == nil || !slices.ContainsFunc(changes, func(ch protocol.FileEvent) bool { return isModuleFile(ch.URI.FsPath()) }) {
		return
	}
	s.restartFailedLoad()
}

// restartFailedLoad re-runs the initial load if it failed and no retry is in
// flight already.
func (s *Server) restartFailedLoad() {
	failed := s.status.loadError()
	if failed == nil || !s.wsLoadRetrying.CompareAndSwap(false, true) {
		return
	}
	retrying := s.spawn(func(ctx context.Context) {
		defer s.wsLoadRetrying.Store(false)
		s.loadWorkspaceAsync(ctx, failed.root)
	})
	if !retrying {
		s.wsLoadRetrying.Store(false)
	}
}

// isModuleFile reports whether path is one of the module-structural files
// whose change can alter the import graph.
func isModuleFile(path string) bool {
	switch filepath.Base(path) {
	case goModFile, goSumFile, goWorkFile, "go.work.sum":
		return true
	default:
		return false
	}
}

// needsGraphReload reports whether ch, a change to a .go file, can only be
// resolved correctly by reloading the import graph (`go list`) rather than
// the cheaper path (revalidateIndex against the graph already loaded):
//
//   - a file already known to the graph (PackageOfFile) being deleted
//     changes that package's GoFiles, which only a reload can discover —
//     an edit to a known file does not, since revalidateIndex's own
//     per-package content hash already covers that case;
//   - a file not known to the graph landing in a directory that is already
//     a known package's directory (knownDirs) also changes that package's
//     GoFiles, whether the event says Created or Changed (some clients
//     coalesce a create immediately followed by a write into one Changed
//     event) — same reasoning, only a reload can discover it.
//
// A file landing in a directory the loaded graph has no package for never gets
// here: that is editorGraph's, which lists the directory alone.
func needsGraphReload(ws *workspace, knownDirs map[string]bool, ch protocol.FileEvent) bool {
	path := ch.URI.FsPath()
	if ws.snap.PackageOfFile(path) != "" {
		return ch.Type == protocol.FileChangeTypeDeleted || packageRenamed(ws, path)
	}
	return knownDirs[filepath.Dir(path)]
}

// packageRenamed reports whether the file at path, which the graph knows, now
// names another package on disk than the graph has it in. The import rules and
// the go command's complaints about the directory follow from the graph.
func packageRenamed(ws *workspace, path string) bool {
	pkg, ok := ws.snap.Package(ws.snap.PackageOfFile(path))
	if !ok || pkg.Name == "" {
		return false
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly)
	return err == nil && f.Name.Name != pkg.Name
}

// packageDirs returns the set of directories snap already has a package
// for, used by needsGraphReload to recognize a new file landing inside an
// already-known package.
func packageDirs(snap *graph.Snapshot) map[string]bool {
	dirs := make(map[string]bool, len(snap.Packages))
	for _, pkg := range snap.Packages {
		dirs[pkg.Dir] = true
	}
	return dirs
}

// revalidateWorkspace re-checks root's workspace after a debounced batch of
// external .go file changes (see watch.go). If reload is true, the import
// graph is reloaded from scratch first (see revalidateGraph) — a
// new/removed file in an already-known package can only be discovered that
// way (see needsGraphReload) — and
// revalidateGraph itself already revalidates the facts index against the
// snapshot it installs, so there is nothing further to do here in that
// case. Otherwise, the facts index is revalidated directly against the
// already-loaded snapshot exactly like the once-at-startup check (see
// revalidateIndex): if it disagrees with what is now on disk, the indexer
// subprocess rebuilds it (or a targeted repair fixes it in place) in the
// background exactly as it does on a cold start.
func (s *Server) revalidateWorkspace(root string, reload bool) {
	if reload {
		s.revalidateGraph(graph.Options{Dir: root, Offline: s.opts.Offline}, []string{allPackagesPattern})
		return
	}
	// s.watch (see watch.go) calls this from its own debounce-timer
	// goroutine, not from a request/notification handler, so there is no
	// handler-scoped ctx to thread through here: s.rpc.Context() is the
	// session-lifetime context that binds the indexer subprocess this may
	// launch to the server's own shutdown (see revalidateIndex).
	s.revalidateIndex(s.context(), root)
}
