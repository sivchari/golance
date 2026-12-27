package index

import (
	"context"
	"fmt"
	"go/token"
	"log"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// Options configures a Build run.
type Options struct {
	// Parallelism bounds the number of packages type-checked concurrently.
	// Defaults to runtime.NumCPU()/2, at most GOMAXPROCS (minimum 1).
	Parallelism int
	// BatchSize is the number of packages accumulated before a
	// store.DB.PutUnitsBatch commit. Defaults to 50.
	BatchSize int
	// ToolchainFingerprint is recorded in each package's UnitPointer and
	// compared on a later Build to force a full revalidation pass after a
	// toolchain upgrade or a fact-extraction semantics change. Defaults to
	// DefaultToolchainFingerprint().
	ToolchainFingerprint string
	// BuildFlagsFingerprint is folded into each package's content hash so
	// a build-flags change (e.g. -tags, GOOS/GOARCH, CGO_ENABLED)
	// invalidates the index. Left empty, it defaults to the snapshot's own
	// [graph.Snapshot.BuildFlagsFingerprint] — the build configuration
	// go/packages actually resolved that snapshot's packages under — so a
	// caller only needs to set this explicitly to pin a different value
	// than the snapshot it is passing (e.g. a test).
	BuildFlagsFingerprint string
	// RelativePaths, if set, stores source file paths (the facts blob's
	// file table and store.UnitPointer.Files) relative to the workspace
	// root (snap.Dir()) instead of as absolute paths, so the resulting CAS
	// blobs and index are valid to open from any directory a caller
	// resolves that same root to — e.g. any git worktree of the same
	// repository (see internal/server.RelativeIndexPaths, the source of
	// truth this should always be set from). Readers (CompareStale, and
	// internal/xref.New) must be given the same value the database was
	// last written with, since two writers using different values into the
	// same database would corrupt each other's path interpretation.
	RelativePaths bool
	// DepCAS is the machine-global, content-addressed store Build persists
	// non-root (standard-library and module-cache) dependency export data
	// into (see internal/depexport's package doc) — distinct from cas
	// above, which holds THIS repository's own root-package facts and
	// export data. nil disables persistence: Build still resolves every
	// dependency correctly (declaration-only source-checking it fresh via
	// internal/depcheck on every miss), just without ever reusing the
	// result across processes or restarts — the same degraded-but-correct
	// behavior a machine whose cache directory could not be opened falls
	// back to (see internal/server's wiring).
	DepCAS *store.CAS
	// Progress, if non-nil, is called after each package finishes
	// processing (built, skipped, or errored), with done counting up to
	// total.
	Progress func(done, total int)

	// Checked, if non-nil, is called by ReindexPackages after
	// each package they process, once what they found of it is recorded.
	Checked func(pkgPath string, err error)

	// Recorded, if non-nil, is called by Build with what it records as wrong
	// with a package, as [DecodeReport] reads it, before any package
	// importing that one is processed. Packages with nothing to record are
	// left out. Calls may be concurrent.
	Recorded func(report []byte)

	// DecodeCacheBudget bounds, in bytes, how much decoded export data a
	// single generation of the shared typecheck.Cache may hold (see
	// cacheGenerations) before Build/ReindexPackages rotates to a fresh (fset,
	// Cache) pair, exactly like internal/server's depCacheHolder bounds its
	// own long-lived cache. Left zero, it defaults to
	// defaultDecodeCacheBudget (512 MiB, the same threshold
	// depCacheHolder's own maxDepCacheBytes uses).
	DecodeCacheBudget int64
}

// withDefaults returns a defaulted copy of *o (o itself is never mutated:
// every field is read, never assigned back through the receiver). Pointer
// receiver only to avoid an 80-byte Options copy on every call (gocritic
// hugeParam) — Go auto-addresses an addressable value like Build's own
// local opts.withDefaults() call below, so this stays callable exactly as
// before wherever the receiver is already an addressable Options value.
func (o *Options) withDefaults() Options {
	d := *o
	if d.Parallelism <= 0 {
		d.Parallelism = max(1, min(runtime.NumCPU()/2, runtime.GOMAXPROCS(0)))
	}
	if d.BatchSize <= 0 {
		d.BatchSize = 50
	}
	if d.ToolchainFingerprint == "" {
		d.ToolchainFingerprint = DefaultToolchainFingerprint()
	}
	if d.DecodeCacheBudget <= 0 {
		d.DecodeCacheBudget = defaultDecodeCacheBudget
	}
	return d
}

// factsRebuildEpoch forces every package into CompareStale's wholeDBStale
// path (see internal/index/revalidate.go) without a real content or
// dependency-export change on disk. Bump it ONLY when a release changes
// fact-extraction semantics — what checkOnePackage records for a given
// source — without any change to how that record is encoded or keyed
// (factsSchemaVersion in unitkey.go covers that case instead; see its doc
// for the distinction). PR #117 instead folded golance's whole release
// version into this fingerprint, so every release forced this same
// wholeDBStale path regardless of whether fact-extraction semantics had
// actually changed: CAS unit keys carry no version (see unitkey.go), so the
// resulting "rebuild" never re-type-checked anything — it walked every
// package, CAS-hit its byte-identical old blob, and rewrote only pointers,
// costing minutes and gigabytes of heap on every upgrade for zero semantic
// benefit. This constant is the precise replacement: a real fact-extraction
// change bumps it, a release that merely changes unrelated code does not.
//
// 4: fields and interface methods reached through a defined type are recorded
// under their declaration's SymbolID (with factsSchemaVersion 10).
//
// 3: generic signatures are fingerprinted, and signature texts recorded
// (with factsSchemaVersion 9).
//
// 2: the SymbolIDs of methods promoted from other packages are recorded
// (with factsSchemaVersion 8, so that no older blob is reused).
//
// 1: directories holding only test files are indexed, and files build
// constraints exclude are not.
const factsRebuildEpoch = 4

// DefaultToolchainFingerprint returns the fingerprint Build records (and
// CompareStale/PackageChanged callers must compare against) when
// Options.ToolchainFingerprint is unset: the Go toolchain version plus
// factsRebuildEpoch.
func DefaultToolchainFingerprint() string {
	return runtime.Version() + " facts-epoch/" + strconv.Itoa(factsRebuildEpoch)
}

// Stats summarizes a completed Build or ReindexPackages run.
type Stats struct {
	Processed int
	Skipped   int
	Errors    int
	Elapsed   time.Duration
	// TypeChecked is the subset of Processed that required an actual
	// parse/type-check (checkAndStoreOutcome): a real package rebuild, as
	// opposed to a CAS hit (Processed-TypeChecked), which resolves a
	// package's export/facts data from a previously-built blob without
	// looking at its source at all. Callers that need to verify a build
	// actually avoided rechecking something (e.g. reverting to
	// previously-seen content) should assert on this directly rather than
	// on wall-clock time, which a shared CI runner's load can make an
	// unreliable proxy for the same fact.
	TypeChecked int
	// Incomplete is the subset of TypeChecked whose facts/export pair was
	// produced from a type-check that reported at least one go/types error
	// (see checkOnePackage's doc for why that check still runs to
	// completion rather than failing the package outright, and what it
	// costs: go/types' own error recovery can silently drop a
	// [store.Ref] for a specific position elsewhere in the same file,
	// without any per-position signal distinguishing that from "genuinely
	// never referenced"). A nonzero count here means cross-reference
	// results (Definition/References/Implementation) for the affected
	// package(s) may be missing entries that a clean type-check would have
	// recorded — each occurrence is also logged by path (see
	// buildResults.record) so the affected package is identifiable without
	// re-running Build under a debugger.
	Incomplete int
	// Changed is only populated by ReindexPackages: the changed package plus every
	// reverse-dependency-closure hop ReindexPackages actually reprocessed (i.e. not
	// skipped — see processUnit's unchangedOutcome path), in the order each
	// was resolved. A skipped hop's combined blob key provably matched what
	// db already had, so its ExportHash could not have changed either;
	// Changed is therefore the exact subset of the walked closure whose
	// export data may actually differ, for a caller to invalidate
	// downstream caches (e.g. a decoded *types.Package cache) against
	// instead of the whole closure ReindexPackages walked to determine that.
	Changed []string
	// CacheGenerations is the number of shared typecheck.Cache generations
	// this run created (see cacheGenerations): 1 for a run whose decoded
	// export data never exceeded Options.DecodeCacheBudget, more for one
	// that rotated to a fresh (fset, Cache) pair one or more times. A value
	// above 1 is expected background cost on a large enough run, not a
	// failure signal — a rotation only ever re-decodes a dependency's
	// export data it needed again, it can never split package identity
	// (see typecheck.Cache's own doc).
	CacheGenerations int
	// PeakHeapBytes is the largest heap the garbage collector found live
	// (runtime/metrics /gc/heap/live:bytes) while Build ran. It excludes
	// garbage not yet collected, so it measures what the build actually
	// keeps resident rather than how much it churns.
	PeakHeapBytes uint64
}

// Build resolves every root (workspace) package in snap against db and cas,
// in dependency order, type-checking only what a stat check and (see the
// package doc's key composition) a CAS lookup cannot rule out as already
// current. Processing is bounded to opts.Parallelism concurrent packages.
// Every check shares one typecheck.Cache generation at a time (see
// cacheGenerations); a generation is never deleted from while checks may
// still be reading it — memory is bounded instead by rotating to a fresh
// generation once decoded export data exceeds Options.DecodeCacheBudget,
// the same whole-pair-swap internal/server's depCacheHolder already uses
// (see typecheck.Cache's own doc for why per-entry eviction cannot safely
// bound memory mid-build).
//
// Build's returned error is reserved for conditions that leave db
// untrustworthy as a whole: a canceled context (see buildResults.recordFatal).
// A package that itself fails to parse or type-check, or a batch that fails
// to commit to db, does not cause an error here — both are only reflected
// in Stats.Errors — since one unbuildable package (or one lost batch) among
// many otherwise-good ones must not make an indexer exit non-zero, withhold
// the build fingerprint (below), and so discard a mostly-successful build's
// own trustworthiness (see buildResults.record and .flushPendingLocked): a
// missing UnitPointer for the affected package(s) is exactly what
// index.CompareStale already detects and repairs on its own, scoped to
// just those packages, without needing the whole database rebuilt.
func Build(ctx context.Context, snap *graph.Snapshot, db *store.DB, cas *store.CAS, opts *Options) (Stats, error) {
	// o is Build's own private, defaulted copy of *opts (withDefaults never
	// mutates opts itself — see its own doc): every use below reads o, not
	// opts, and &o is threaded through the call chain in place of a second
	// Options parameter copy at each hop (gocritic hugeParam).
	o := opts.withDefaults()
	o.BuildFlagsFingerprint = snap.WithToolchain(resolveBuildFlagsFingerprint(snap, o.BuildFlagsFingerprint))
	o.ToolchainFingerprint = withToolchain(o.ToolchainFingerprint, snap)
	start := time.Now()

	keys := newKeyTable(ctx, db)
	exp := newCASExportSource(ctx, cas, keys)
	// depMeta/depProvider resolve every non-root (stdlib/module-cache)
	// package this run's Importer needs, by declaration-only
	// source-checking it via internal/depcheck (never invoking the Go
	// toolchain's own compiler — see internal/depexport's package doc, the
	// replacement for the removed `go list -export`/graph.Snapshot.ExportFile
	// path). depExp persists each result in o.DepCAS so a dependency
	// already checked by THIS run, an earlier one, or even a different
	// repository's indexer never needs rechecking on this machine again.
	// depProvider's own LRU is sized to o.Parallelism (depcheck.
	// RecommendedCap), not to this run's whole non-root package count: see
	// RecommendedCap's own doc for why holding every non-root package live
	// for the run's entire duration — this used to do exactly that — is what
	// drove a large workspace's peak RSS past its safety cap, and for the
	// real, measured thrashing regression a batch run like this one still
	// risks at DefaultCap's much smaller, navigation-sized capacity.
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depRead := newDepReader()
	keys.local.read = depRead
	depProvider := depcheck.NewProvider(depMeta, depcheck.Options{Cap: depcheck.RecommendedCap(nonRootCount(snap), o.Parallelism), Arch: snap.BuildContext().GOARCH, ReadFile: depRead})
	// MemoizeForRun: depProvider's own LRU (sized above) can evict a widely-
	// shared dependency between two separate top-level ExportData calls this
	// one Build call makes for it — see depexport.Cache's own doc for the
	// confirmed round-trip corruption that produces (two non-identical
	// instances of the same import path woven into one dependent's own
	// exported API). depExp is fresh per Build call, so memoizing every
	// resolved path for its lifetime costs nothing beyond this run.
	depExp := depexport.NewCache(o.DepCAS, depMeta, depProvider, depexport.Options{BuildFlagsFingerprint: o.BuildFlagsFingerprint, MemoizeForRun: true})
	depExp.ReadThrough(depRead)
	gens := newCacheGenerations(o.DecodeCacheBudget, func() *cacheGeneration {
		fset := token.NewFileSet()
		cache := typecheck.NewCache()
		return &cacheGeneration{fset: fset, cache: cache, imp: typecheck.NewImporter(fset, exp, depExp, cache)}
	})
	slots := make(chan struct{}, o.Parallelism)

	sched, total := newScheduler(snap)
	if total == 0 {
		return Stats{}, nil
	}
	results := newBuildResults(db, o.BatchSize)
	heap := startHeapSampler(500 * time.Millisecond)

	// Produce every dependency's export data up front, in parallel: the
	// checks below would otherwise build it one import at a time, and the
	// server, waiting on this build, can use each blob as soon as it lands.
	depExp.Prefetch(ctx, dependencyImports(snap))

	var wg sync.WaitGroup
	for path := range sched.ready {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			defer sched.finish(path)

			done := runBuildJob(ctx, slots, gens, exp, snap, db, cas, keys, &o, path, results)
			if o.Progress != nil {
				o.Progress(done, total)
			}
		}(path)
	}
	wg.Wait()

	results.flush()
	stats, err := results.result()
	stats.Elapsed = time.Since(start)
	stats.CacheGenerations = gens.count()
	stats.PeakHeapBytes = heap.stopAndPeak()
	log.Printf("index: peak live heap %d MiB; decode cache %d generation(s), current generation %d MiB decoded (budget %d MiB)",
		stats.PeakHeapBytes>>20, stats.CacheGenerations, gens.currentBytes()>>20, o.DecodeCacheBudget>>20)
	if err == nil {
		// Record the toolchain this run checked db against, so a later
		// revalidation pass (see CompareStale, used by
		// internal/server.indexNeedsRebuild) can rule out a toolchain
		// change with one cheap read instead of inspecting every package.
		// Only recorded on a run with no fatal error: a canceled run's db is
		// exactly what that check must not trust. A non-fatal batch commit
		// failure (buildResults.flushPendingLocked) still reaches this
		// branch, so the fingerprint is recorded and the next revalidation
		// pass judges only the specific packages that batch lost as stale,
		// not the whole database.
		if fpErr := db.PutBuildFingerprint(o.ToolchainFingerprint); fpErr != nil {
			err = fmt.Errorf("index: record build fingerprint: %w", fpErr)
		}
	}
	return stats, err
}

// resolveBuildFlagsFingerprint returns fp unchanged when non-empty, or
// snap's own [graph.Snapshot.BuildFlagsFingerprint] otherwise. Every real
// production caller of Build/ReindexPackages/CompareStale/
// PackageChanged leaves its own build-flags fingerprint parameter empty
// (see the package doc), so this is what actually makes a GOFLAGS/GOOS/
// GOARCH/CGO_ENABLED change reach the cache key in practice; an explicit fp
// lets a test (or a future caller with a reason to) pin a specific value
// instead of snap's.
func resolveBuildFlagsFingerprint(snap *graph.Snapshot, fp string) string {
	if fp != "" {
		return fp
	}
	return snap.BuildFlagsFingerprint()
}

// nonRootCount returns the number of non-root (stdlib/module-cache)
// packages in snap — the sizing input for depcheck.RecommendedCap (see
// Build's and ReindexPackages's identical use).
func nonRootCount(snap *graph.Snapshot) int {
	n := 0
	for _, pkg := range snap.Packages {
		if !pkg.Root {
			n++
		}
	}
	return n
}

// dependencyImports returns the dependency packages snap's workspace
// packages import, from their test files as much as from the rest: the seeds
// whose closures hold every export data blob a check of the workspace can
// need.
func dependencyImports(snap *graph.Snapshot) []string {
	meta := depcheck.NewGraphMetadataSource(snap)
	seen := map[string]bool{"unsafe": true}
	var deps []string
	for path, pkg := range snap.Packages {
		if !meta.IsWorkspace(path) {
			continue
		}
		for _, imports := range [][]string{pkg.Imports, pkg.TestImports} {
			for _, imp := range imports {
				if seen[imp] || meta.IsWorkspace(imp) {
					continue
				}
				seen[imp] = true
				deps = append(deps, imp)
			}
		}
	}
	slices.Sort(deps)
	return deps
}

// acquire takes one of slots, or returns ctx's error once ctx is done, even
// with a slot free.
func acquire(ctx context.Context, slots chan struct{}) error {
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	// Both cases ready, select picks either.
	if err := ctx.Err(); err != nil {
		<-slots
		return err
	}
	return nil
}

// runBuildJob acquires a slot, processes one package via processUnit,
// releases the slot, and records the outcome. It returns results.record's
// running total. A failure to acquire (ctx canceled) is fatal and recorded via
// recordFatal; any error processUnit itself returns is a single package's
// own failure and never aborts the run (see buildResults.record's doc).
//
// gens.acquire is called only after the slot is acquired, not before: a job
// stalled waiting for one must not bind to a generation that goes past
// budget while it waits, since that would still leave it decoding into a
// generation some concurrently-running job has already rotated past.
func runBuildJob(ctx context.Context, slots chan struct{}, gens *cacheGenerations, exp *casExportSource, snap *graph.Snapshot, db *store.DB, cas *store.CAS, keys *keyTable, opts *Options, path string, results *buildResults) int {
	if err := acquire(ctx, slots); err != nil {
		return results.recordFatal(err)
	}
	gen := gens.acquire()
	outcome, skipped, typeChecked, err := processUnitRecovered(ctx, gen.fset, gen.imp, exp, snap, db, cas, keys, opts, path, readFileDisk, true)
	<-slots
	if err == nil && opts.Recorded != nil {
		if report := recorded(db, path, outcome); report != nil {
			opts.Recorded(report)
		}
	}
	return results.record(path, outcome, skipped, typeChecked, err)
}

// recorded returns the report db holds, or is about to, of path after a check
// that had outcome.
func recorded(db *store.DB, path string, outcome *unitOutcome) []byte {
	if outcome != nil && outcome.entry != nil {
		return outcome.entry.Report
	}
	// Left unchanged, the package keeps what was recorded before. A read
	// that fails leaves it to be read with the rest.
	report, _ := db.Report(store.Hash(path))
	return report
}

// processUnitRecovered wraps processUnit with a panic recovery so that one
// poisoned package (e.g. a type-checker edge case facts extraction does not
// yet handle) degrades that single package into a processing error instead
// of crashing the whole run mid-way, taking down every other package's
// results with it. Both Build (via runBuildJob, always reading from disk)
// and ReindexPackages (via reindexOne, whose changed package may read through an
// editor overlay) call through here with their own reader/trustStat, so
// panic containment is identical for both without either caller's read
// semantics changing. A recovered panic is reported exactly like any other
// single-package processUnit error — see runBuildJob's and reindexOne's own
// docs for how each caller folds that into its fatal-vs-per-package split.
// The panic value and package path are logged (via the standard logger,
// since Options carries none) because a per-package error is otherwise only
// counted into Stats.Errors and discarded — without this, a panic's cause
// would vanish entirely instead of merely being contained.
//
// This is also the one place that completes processUnit's own "calls
// keys.set on success" half of keyTable's set-or-fail invariant (see
// keyTable's doc): whenever processUnit returns (or panics, converted to an
// error above) a non-nil err, that means it did not itself call keys.set for
// path, so this always calls keys.fail for path in that case — regardless
// of which of processUnit's several error-return sites was hit — so a
// dependent looked up through keys later in this same run can never
// silently resolve path against a stale prior-run record for it.
func processUnitRecovered(ctx context.Context, fset *token.FileSet, imp *typecheck.Importer, exp *casExportSource, snap *graph.Snapshot, db *store.DB, cas *store.CAS, keys *keyTable, opts *Options, path string, reader FileReader, trustStat bool) (outcome *unitOutcome, skipped, typeChecked bool, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("index: panic processing package %s: %v\n%s", path, rec, debug.Stack())
			outcome, skipped, typeChecked = nil, false, false
			err = fmt.Errorf("index: panic processing package %s: %v", path, rec)
		}
		if err != nil {
			keys.fail(path, err)
		}
	}()
	return processUnit(ctx, fset, imp, exp, snap, db, cas, keys, opts, path, reader, trustStat)
}
