// Package depexport produces and persists gcexportdata-encoded export data
// for non-root (standard library and module-cache) dependency packages, by
// declaration-only source-type-checking them via internal/depcheck — never
// invoking the Go toolchain's own compiler — and caching the result in a
// machine-global, content-addressed store shared by every golance session
// and workspace on this machine.
//
// This replaces internal/graph's loadDepExportFiles/Snapshot.ExportFile
// (`go list -export`), which made the Go toolchain COMPILE every
// dependency package to obtain its export data: on a cold GOCACHE, that
// meant dozens of full ~400-500MB `compile` processes running at once for
// a large dependency closure (the field report this package exists to
// fix). Declaration-only type-checking (depcheck's IgnoreFuncBodies) is a
// small fraction of a full compile's cost, and once a dependency's export
// data has been produced ONCE on this machine — by any golance session,
// for any repository, ever — every later resolution of it is a single CAS
// read plus a gcexportdata.Read decode: no type-checking, no toolchain
// invocation, at all. gopls resolves these same dependencies the same way,
// by type-checking their real source rather than the compiler's export
// data (see internal/depcheck's own package doc); this package only adds
// the persistence internal/depcheck's small, per-process, in-memory LRU
// deliberately does not attempt (see depcheck.Provider's doc on that
// tradeoff).
//
// # Cache identity
//
// A blob is keyed by the running Go toolchain's version, a build-flags
// fingerprint, schemaVersion, the package's path, directory and file names,
// and the key of every package it imports — and so, transitively, of its
// whole closure, because export data embeds the dependency declarations it
// references. Files in the module cache, or in the GOROOT of a release of Go,
// are not hashed: those trees are immutable (the module cache is
// content-addressed by version and read-only), so the directory already
// identifies the content. A dependency outside them — a local replace target,
// or the standard library of a tree built from source (see graph.Release) —
// has its file contents hashed as well, so an edit changes its key and every
// dependent's. Workspace packages
// are never persisted: they change with every edit and are served by the
// facts index.
//
// A package one of whose imports could not be had — most commonly one
// momentarily unresolvable in the current graph — is returned to the caller
// that asked but never persisted, so a transient failure in one workspace
// cannot poison every repository on the machine for up to GCMaxAge. A file
// that does not parse or type-check, say one written for a newer Go, says the
// same every time, so what could be read of such a package is persisted like
// any other, apart and reported as incomplete: checking it again on each
// request would cost a whole dependency closure.
//
// # Production
//
// Missing blobs are built bottom-up: each package is type-checked
// (declarations only) against its imports' export data, independent packages
// in parallel, so no package is ever checked from source twice and nothing
// but the encoded result outlives its check.
package depexport

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/flight"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// schemaVersion guards the CAS key against a change in this package's own
// digest composition or the export-data format Cache persists — bump
// whenever either changes, so a stale, differently-shaped blob a prior
// golance build produced is never misread as current by a newer one. Bumped
// to 2 for the fix closing the decode-fast-path export corruption (see
// internal/server.ensureDepProvider's doc): a machine whose CAS directory
// already holds a blob written before that fix may hold one
// that gcexportdata.Write accepted but a later gcexportdata.Read cannot
// reliably decode — this bump forces every such pre-fix entry to be treated
// as a miss and rechecked fresh under the now-decode-disabled export
// Provider, rather than trusting whatever content-addressed hit it finds.
// Bumped to 3 when the key started covering the whole import closure.
// Bumped to 4 when cgo files started being checked rather than skipped,
// which changes the declarations a cgo package exports.
const schemaVersion = 4

// GC sizing for Cache's CAS directory, passed to (*store.CAS).MaybeGCAged
// by a caller that owns the *store.CAS itself (internal/server and
// cmd/golance — see their own wiring): unlike internal/store's per-repo
// GCInterval/GraceWindow, there is no UnitPointer-derived mark set this
// cache's blobs could ever be checked against (see (*store.CAS).GCAged's
// own doc) — GC here is age-only, and sized far more conservatively than a
// per-repo cache's, matching this package's own "computed once per machine
// ever" goal: a dependency that has not been resolved by ANY workspace on
// this machine in GCMaxAge is a strong signal it is genuinely no longer in
// use anywhere, not merely between one repository's ordinary builds.
const (
	// GCInterval bounds how often a MaybeGCAged caller actually walks this
	// cache's directory; a call in between is a cheap stamp-file stat.
	GCInterval = 7 * 24 * time.Hour
	// GCMaxAge is how long an unresolved blob survives before GC reclaims
	// it.
	GCMaxAge = 90 * 24 * time.Hour
)

// Options configures a Cache.
type Options struct {
	// GoVersion identifies the running Go toolchain in every digest this
	// Cache computes, so a toolchain upgrade (which can change a stdlib
	// package's own declarations, or this process's compiled-in
	// gcexportdata format) never reuses a blob a different toolchain
	// produced. Defaults to runtime.Version().
	GoVersion string
	// BuildFlagsFingerprint is folded into every digest this Cache
	// computes, so two workspaces built with different build tags/flags
	// never share a blob for the same import path. Optional; "" (the
	// common case today — see index.Options.BuildFlagsFingerprint's own
	// doc) folds in nothing extra.
	BuildFlagsFingerprint string
	// GOROOT and GOModCache identify the directory trees Cache treats as
	// immutable (see the package doc's "Cache identity" section) and so safe
	// to persist by identity alone, GOROOT only if it is a release of Go.
	// Both default to the running
	// GO TOOLCHAIN's own values (defaultGOROOT's and defaultGOModCache's
	// `go env GOROOT`/`go env GOMODCACHE`, NOT runtime.GOROOT() — see
	// defaultGOROOT's own doc for why that distinction matters) when empty;
	// overridable so a test can point Cache at a throwaway module cache
	// under testdata instead of the real one.
	GOROOT     string
	GOModCache string
	// MemoizeForRun, if set, makes Cache remember every pkgPath it
	// successfully resolves (blob, complete, and ok — including a genuine
	// ok=false "not known to the graph" answer) for as long as this Cache
	// instance lives, regardless of persist/immutability — see Cache's own
	// doc for why this matters and why it defaults to off.
	MemoizeForRun bool
}

// Cache resolves and persists export data for non-root packages, backed by
// a machine-global store.CAS; a *depcheck.Provider does the declaration-only
// checks a cache miss requires. Implements typecheck.ExportSource. Safe for
// concurrent use. cas may be nil (e.g. a test, or a machine whose cache
// directory could not be created): every ExportData call then still resolves
// correctly, by having provider check pkgPath and its imports from source,
// just without persisting or reusing anything.
//
// provider should not have depcheck.Provider.SetExportSource called on it:
// without a CAS, Cache re-serializes provider.Package's result, and decode
// output mixed into that result is one more way the *types.Package graph can
// end up inconsistent (see encode, whose round-trip check is what actually
// guarantees no undecodable blob is ever returned).
//
// Options.MemoizeForRun closes a SEPARATE, confirmed corruption class:
// provider's own LRU (sized by RecommendedCap, bounded
// on purpose — see its own doc) is the ONLY identity source for a pkgPath
// this Cache is not persisting (a non-immutable directory — see the
// package doc's "Cache identity" section — most concretely a WORKSPACE
// package reached via the indexer's own #122-era withheld-export fallback,
// but any persist=false path qualifies), for EVERY caller across an entire
// Build/ReindexPackages run, not just within one provider.Package call
// (closureScope's own protection — see internal/typecheck.Cache's own doc
// for the identical, already-fixed, append-only version of this).
// provider's own
// cross-call "dependency-based pin" (see depcheck.Provider.Delete's doc)
// only protects pkgPath for as long as SOME OTHER still-cached entry
// happens to claim it as a dependency; once that claiming entry itself is
// evicted — an ordinary event over a large build, and MORE frequent the
// more separate top-level callers a withheld root package's fallback now
// has (#122 multiplies exactly that) — pkgPath becomes eligible for
// eviction too, and the NEXT caller's resolve() re-checks it from scratch,
// producing a non-identical *types.Package for the same import path.
// Confirmed root cause of every observed WriteExport/ReadExport
// round-trip-decode panic in production so far (see
// typecheck.DuplicateImportPath's own doc): two dependents of a shared,
// widely-used cluster (github.com/microsoft/kiota-abstractions-go and a
// workspace package built on it) each independently re-checking it,
// producing two non-identical instances later woven into one consumer's
// own exported API. Memoizing every resolved pkgPath (bytes only, not the
// live *types.Package graph — a small, fixed cost per distinct path this
// run actually touches, unlike provider's own much larger live working
// set RecommendedCap bounds) for THIS Cache instance's own lifetime makes
// every resolve()for pkgPath within one run return byte-identical results
// regardless of how many separate callers ask, or how provider's own LRU
// has churned in between — closing the window without needing provider's
// LRU to hold anything longer than it already does.
//
// Left off by default (zero value) because Cache is also used by
// internal/server across a long-lived session spanning many file edits
// (see ensureDepProvider's own doc): a non-immutable (workspace) package's
// content genuinely CAN change between two ExportData calls there, and
// this Cache has no invalidation hook for an in-process memo the way
// typecheck.Cache's Invalidate gives its own decoded-package cache — memoizing
// unconditionally would serve stale bytes after an edit. internal/index's
// own Build/ReindexPackages, which construct a brand-new Cache per call (see
// index.go/reindex.go), are the only current callers that opt in.
type Cache struct {
	cas      *store.CAS
	meta     depcheck.MetadataSource
	provider *depcheck.Provider

	goVersion  string
	buildFP    string
	goroot     string // "" for one built from source
	gomodcache string
	memoizeRun bool
	unsaved    func(path string) ([]byte, bool)
	read       func(path string) ([]byte, error) // see ReadThrough

	builds  flight.Group[buildResult]  // one per package and key, with a CAS
	sources flight.Group[exportResult] // one per package, without

	slots chan struct{} // bounds concurrent package checks across all resolutions
	// writers bounds the export data written before anything asks for it.
	writers chan struct{}

	pendingMu sync.Mutex
	pending   map[uint64]buildResult // see setPending

	stableMu sync.Mutex
	stable   map[string]*node // see node.stable

	files sync.Map // path to fileContent, see Cache.content

	localMu    sync.Mutex
	local      map[uint64][]byte // see held
	localBytes int

	failedMu sync.Mutex
	failed   map[uint64]error // by node key, see fail

	memoMu sync.Mutex
	memo   map[string]memoEntry
}

// memoEntry is one pkgPath's remembered resolve() result, used only when
// Options.MemoizeForRun is set (see Cache's own doc).
type memoEntry struct {
	data  []byte
	fault fault
	ok    bool
}

// NewCache returns a Cache resolving non-root package metadata via meta
// (typically depcheck.NewGraphMetadataSource over the same *graph.Snapshot
// provider itself resolves against — see depcheck.MetadataSource),
// declaration-only checking a cache miss via provider, and persisting the
// result in cas. See Cache's own doc for provider's decode-disabled
// invariant.
func NewCache(cas *store.CAS, meta depcheck.MetadataSource, provider *depcheck.Provider, opts Options) *Cache {
	goVersion := opts.GoVersion
	if goVersion == "" {
		goVersion = runtime.Version()
	}
	goroot := opts.GOROOT
	if goroot == "" {
		goroot = defaultGOROOT()
	}
	if _, released := graph.Release(goroot); !released {
		goroot = ""
	}
	gomodcache := opts.GOModCache
	if gomodcache == "" {
		gomodcache = defaultGOModCache()
	}
	return &Cache{
		cas: cas, meta: meta, provider: provider, read: readDisk,
		goVersion: goVersion, buildFP: opts.BuildFlagsFingerprint,
		goroot: goroot, gomodcache: gomodcache,
		memoizeRun: opts.MemoizeForRun,
		memo:       make(map[string]memoEntry),
		slots:      make(chan struct{}, runtime.GOMAXPROCS(0)),
		writers:    make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2)),
		pending:    make(map[uint64]buildResult),
		stable:     make(map[string]*node),
		local:      make(map[uint64][]byte),
		failed:     make(map[uint64]error),
	}
}

// PreferUnsaved makes c derive packages in mutable directories from source's
// content of a file, where it has one, rather than from disk; what is derived
// from content differing from disk is not persisted. It must be called before
// c is used.
func (c *Cache) PreferUnsaved(source func(path string) (content []byte, ok bool)) {
	c.unsaved = source
}

// ReadThrough makes c read the Go files it keys and checks with read rather
// than from disk. A caller that keys its own results by the same files passes
// the reader it hashes them with, so that both see one content. read is asked
// for a file again only once its state on disk has changed. It must be called
// before c is used.
func (c *Cache) ReadThrough(read func(path string) ([]byte, error)) {
	c.read = read
}

// ExportData implements typecheck.ExportSource: resolves pkgPath's export
// data either from the persistent, machine-global CAS (a package this
// machine has already checked — this run, an earlier one, or a different
// workspace entirely) or by declaration-only source-checking it via c's
// depcheck.Provider and persisting the result for next time (see the
// package doc's "Cache identity" section for when persisting is safe at
// all). ok is false only when pkgPath is not known to c's MetadataSource —
// should not happen for anything an Importer actually asks for, since it
// only ever asks for a package the same *graph.Snapshot already reported
// as a real import edge.
//
// pkgPath must never be "unsafe": types.Unsafe has no source of its own and
// gcexportdata.Write (via WriteExport, below) panics unconditionally trying
// to serialize it. typecheck.Importer.ImportFrom special-cases "unsafe"
// before ever reaching an ExportSource (see its own doc) — this Cache's
// only current caller — so this method never actually sees it; that
// special case, not anything in this package or in depcheck.Provider
// (which only special-cases "unsafe" for ITS OWN recursive import
// resolution, a separate call path that never reaches ExportData at all),
// is what upholds this precondition.
func (c *Cache) ExportData(pkgPath string) ([]byte, bool, error) {
	blob, _, ok, err := c.resolve(pkgPath)
	return blob, ok, err
}

// ExportDataComplete is ExportData's richer variant, additionally reporting
// whether the returned bytes came from a complete check — see
// depcheck.CheckedPackage.Incomplete's identical meaning. Implements depcheck.ExportSource (a structural interface depcheck itself
// declares, so depcheck need not import this package — see its own doc):
// depcheck.Provider's ctxImporter consumes this to propagate incompleteness
// through its decode fast path for a TRANSITIVE import exactly the way a
// full recursive check already does for a directly-requested one.
func (c *Cache) ExportDataComplete(pkgPath string) (data []byte, complete, ok bool, err error) {
	return c.resolve(pkgPath)
}

// ExportDataFromCache resolves pkgPath's export data ONLY from the
// persistent CAS, never falling through to a from-source check on a miss —
// unlike ExportData/ExportDataComplete, which always do.
// ok is false whenever no CAS entry already exists for pkgPath: because
// pkgPath is one Cache never persists at all (see the package doc's "Cache
// identity" section), because the CAS itself is nil (see NewCache's
// own doc), or because it is simply not there yet. Used by a caller that
// must never let a single query trigger an unbounded, recursive from-source
// check of pkgPath's whole transitive closure — see
// internal/server.depCacheHolder.importer's cold-index-build gate, the only
// current caller: while the facts index is still building, the closure this
// package's own indexer subprocess is already checking would otherwise be
// checked a second time, in-process, by the server itself (the field
// symptom this exists to fix — see internal/server's own doc on the
// gate for the full chain).
func (c *Cache) ExportDataFromCache(pkgPath string) (data []byte, ok bool, err error) {
	if c.cas == nil {
		return nil, false, nil
	}
	n := c.newWalker().node(pkgPath)
	if n == nil || !n.persist {
		return nil, false, nil
	}
	blob, _, hit, err := c.persisted(context.Background(), n)
	return blob, hit, err
}

// persisted returns the export data the CAS holds for n, and its fault.
func (c *Cache) persisted(ctx context.Context, n *node) (blob []byte, f fault, ok bool, err error) {
	for _, f = range []fault{noFault, sourceFault} {
		if blob, ok, err = c.cas.Get(ctx, f.key(n.key)); ok || err != nil {
			return blob, f, ok, err
		}
	}
	return nil, noFault, false, nil
}

// resolve is ExportData's and ExportDataComplete's shared implementation.
// See Cache's own doc for the MemoizeForRun tier this checks first and
// populates last.
func (c *Cache) resolve(pkgPath string) (data []byte, complete, ok bool, err error) {
	if e, known := c.memoized(pkgPath); known {
		return e.data, e.fault == noFault, e.ok, nil
	}

	data, f, ok, err := c.resolveUnmemoized(pkgPath)
	// A transient failure (e.g. a momentarily unresolvable transitive
	// import) is never memoized: the NEXT call may legitimately succeed once
	// whatever made this one fail resolves. An incomplete but usable result
	// IS memoized: incompleteness is not an error here.
	if err != nil {
		return data, false, ok, err
	}
	e := c.memoize(pkgPath, memoEntry{data: data, fault: f, ok: ok})
	return e.data, e.fault == noFault, e.ok, nil
}

// memoized returns the result recorded for pkgPath, which there never is
// without MemoizeForRun.
func (c *Cache) memoized(pkgPath string) (memoEntry, bool) {
	if !c.memoizeRun {
		return memoEntry{}, false
	}
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	e, known := c.memo[pkgPath]
	return e, known
}

// memoize records e as pkgPath's result under MemoizeForRun and returns the
// result callers must use.
//
// The first result recorded wins: two independently resolved results for one
// path are exactly the divergence MemoizeForRun exists to prevent.
func (c *Cache) memoize(pkgPath string, e memoEntry) memoEntry {
	if !c.memoizeRun {
		return e
	}
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	if first, known := c.memo[pkgPath]; known {
		return first
	}
	c.memo[pkgPath] = e
	return e
}

// resolveUnmemoized is resolve for a caller that found no memoized result.
func (c *Cache) resolveUnmemoized(pkgPath string) (data []byte, f fault, ok bool, err error) {
	if c.cas == nil {
		return c.resolveFromSource(pkgPath)
	}
	ctx := context.Background()
	n := c.newWalker().node(pkgPath)
	if n == nil {
		return nil, noFault, false, nil
	}
	if n.persist {
		if blob, f, hit, err := c.persisted(ctx, n); hit || err != nil {
			return blob, f, hit, err
		}
	}
	t := c.newBuilder().schedule(ctx, n)
	<-t.done
	blob, err := c.data(ctx, t)
	if err != nil {
		return nil, noFault, false, err
	}
	return blob, t.res.fault, true, nil
}

// exportResult is what resolveFromSource's concurrent callers share: the
// resolved blob and its fault.
type exportResult struct {
	blob  []byte
	fault fault
}

// resolveFromSource is resolveUnmemoized without a CAS: with nowhere to keep
// dependency export data, pkgPath is checked by c.provider, which resolves
// and caches its imports in memory.
func (c *Cache) resolveFromSource(pkgPath string) (data []byte, f fault, ok bool, err error) {
	if _, _, _, ok := c.meta.Package(pkgPath); !ok {
		return nil, noFault, false, nil
	}
	// A flight memoizes before it ends, so a caller that missed the memo and
	// then the flight finds the result here instead of checking again.
	res, err := c.sources.Do(pkgPath, func() (exportResult, error) {
		if e, known := c.memoized(pkgPath); known {
			return exportResult{blob: e.data, fault: e.fault}, nil
		}
		cp, err := c.provider.Package(context.Background(), pkgPath)
		if err != nil {
			return exportResult{}, fmt.Errorf("depexport: check %s: %w", pkgPath, err)
		}
		blob, err := encode(cp.Types(), c.provider.FileSet(), cp.FirstError(), func(blob []byte) error {
			// The imports came from the provider, which may have held two
			// instances of one: decode against none of them.
			_, err := typecheck.ReadExport(blob, token.NewFileSet(), pkgPath, typecheck.NewCache())
			return err
		})
		if err != nil {
			return exportResult{}, err
		}
		// Nothing is kept here, so what was wrong makes no difference.
		var f fault
		if cp.Incomplete() {
			f = importFault
		}
		e := c.memoize(pkgPath, memoEntry{data: blob, fault: f, ok: true})
		return exportResult{blob: e.data, fault: e.fault}, nil
	})
	if err != nil {
		return nil, noFault, false, err
	}
	return res.blob, res.fault, true, nil
}

// encode writes pkg's export data, refusing to return a blob that verify, which
// decodes it again, rejects. firstErr is the check's first reported error ("" if none),
// folded into a failure so the log says what the check itself saw.
func encode(pkg *types.Package, fset *token.FileSet, firstErr string, verify func(blob []byte) error) ([]byte, error) {
	if firstErr == "" {
		firstErr = "(none)"
	}
	pkgPath := pkg.Path()
	if dup := typecheck.DuplicateImportPath(pkg); dup != "" {
		return nil, fmt.Errorf("depexport: export data for %s would reference two non-identical packages both named %q (declaration-only check reported: %s): see typecheck.DuplicateImportPath's doc", pkgPath, dup, firstErr)
	}
	blob, err := writeExportRecovered(pkg, fset)
	if err != nil {
		return nil, fmt.Errorf("depexport: write export data for %s (declaration-only check reported: %s): %w", pkgPath, firstErr, err)
	}
	// gcexportdata.Write happily serializes a *types.Package graph that
	// contains two non-identical *types.Package instances for the same
	// import path — c.provider's own LRU eviction can produce exactly that
	// within a single recursive check, when a widely-shared dependency gets
	// evicted and re-checked from scratch partway through resolving a
	// package's transitive imports (see depcheck.DefaultCap's own doc). The
	// resulting blob writes without error but panics on decode, so decoding
	// it again is what catches the corruption, whichever mechanism produced
	// it.
	if err := verify(blob); err != nil {
		return nil, fmt.Errorf("depexport: export data for %s does not round-trip decode (declaration-only check reported: %s): %w", pkgPath, firstErr, err)
	}
	return blob, nil
}

// writeExportRecovered calls typecheck.WriteExport, converting a panic into
// a returned error instead of crashing encode's own caller: a
// declaration-only check's error recovery can leave a declaration reachable
// from cp's exported API — most concretely a generic instantiation's
// synthesized method — with an invalid or missing *types.Signature, which
// gcexportdata's writer has no guard for (confirmed reproducible: a panic
// inside internal/gcimporter's non-shallow doDecl, go/types.(*Signature).Recv
// on a nil receiver, not an internalError-typed panic, so gcimporter's own
// recover re-panics it — see internal/index.writeAndValidateExport's
// identical recovery for the same confirmed mechanism on the root-package
// export path).
func writeExportRecovered(pkg *types.Package, fset *token.FileSet) (blob []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			// See internal/index.writeAndValidateExport's identical split:
			// the stack is logged (otherwise unrecoverable once this defer
			// returns), not folded into err, which stays a one-line
			// diagnostic sample.
			log.Printf("depexport: write export data for %s panicked: %v\n%s", pkg.Path(), r, debug.Stack())
			err = fmt.Errorf("write export data for %s panicked: %v", pkg.Path(), r)
		}
	}()
	return typecheck.WriteExport(pkg, fset)
}

// immutable reports whether dir falls under GOModCache or a released GOROOT —
// the directory trees this Cache treats as content-stable by path alone (see
// the package doc's "Cache identity" section).
func (c *Cache) immutable(dir string) bool {
	return underDir(dir, c.goroot) || underDir(dir, c.gomodcache)
}

// Immutable reports whether dir lies in the module cache, or in the running
// toolchain's GOROOT if that is a release of Go, where what a path holds never
// changes.
func Immutable(dir string) bool {
	return underDir(dir, defaultReleasedGOROOT()) || underDir(dir, defaultGOModCache())
}

// defaultReleasedGOROOT is defaultGOROOT, or "" for one built from source.
var defaultReleasedGOROOT = sync.OnceValue(func() string {
	if _, released := graph.Release(defaultGOROOT()); released {
		return defaultGOROOT()
	}
	return ""
})

// underDir reports whether path is root itself or falls somewhere under
// it, purely lexically (via filepath.Rel) — root's own callers (immutable)
// always pass an already-resolved, absolute directory on both sides, so no
// symlink resolution is attempted here.
func underDir(path, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// defaultGOROOT resolves the USER's actual toolchain GOROOT — deliberately
// NOT runtime.GOROOT(), which returns the GOROOT baked into THIS BINARY's
// own build (wrong the moment the binary runs on a different machine than
// it was built on, e.g. a goreleaser-built release binary: SA1019 flags
// runtime.GOROOT as deprecated for exactly this reason since Go 1.24).
// Mirrors internal/langfeat's identical goroot resolution (`go env GOROOT`,
// the officially supported way to locate it, falling back to $GOROOT when
// the go binary is not on PATH) rather than importing that package's
// unexported helper: langfeat is a higher-level UI package depending on
// internal/check/depcheck, not a dependency this low-level package should
// take on. Computed once per process for the same reason
// defaultGOModCache is: a `go env` subprocess per Cache construction would
// add a spawn to every first call for no benefit, and GOROOT cannot change
// without a process restart in practice.
var defaultGOROOT = sync.OnceValue(func() string {
	if out, err := exec.Command("go", "env", "GOROOT").Output(); err == nil {
		if root := strings.TrimSpace(string(out)); root != "" {
			return root
		}
	}
	return os.Getenv("GOROOT")
})

// defaultGOModCache returns the running environment's module cache
// directory: $GOMODCACHE if set, otherwise `go env GOMODCACHE` (which also
// sees a value set via `go env -w`, unlike the environment variable alone),
// falling back to $GOPATH/pkg/mod (Go's own documented default) if even
// that fails — e.g. no `go` binary on PATH, which should not happen inside
// golance's own process (it IS a Go program) but is guarded rather than
// assumed. Computed once per process: the module cache location cannot
// change without a process restart in practice, and a Cache-per-call
// re-invocation of `go env` would add a subprocess spawn to every first
// Cache construction for no benefit.
var defaultGOModCache = sync.OnceValue(func() string {
	if v := os.Getenv("GOMODCACHE"); v != "" {
		return v
	}
	if out, err := exec.Command("go", "env", "GOMODCACHE").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}
	gopath := os.Getenv("GOPATH")
	if gopath == "" {
		home, _ := os.UserHomeDir()
		gopath = filepath.Join(home, "go")
	}
	return filepath.Join(gopath, "pkg", "mod")
})
