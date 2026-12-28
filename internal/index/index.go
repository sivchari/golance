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

// withDefaults returns a defaulted copy of *o.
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

// indexRun owns the state shared by packages in one Build or ReindexPackages call.
// Each package pins a single generation for its entire check.
type indexRun struct {
	started time.Time
	snap    *graph.Snapshot
	db      *store.DB
	cas     *store.CAS
	opts    Options
	keys    *keyTable
	exp     *casExportSource
	depExp  *depexport.Cache
	gens    *cacheGenerations
}

func newIndexRun(ctx context.Context, snap *graph.Snapshot, db *store.DB, cas *store.CAS, opts *Options) *indexRun {
	o := opts.withDefaults()
	o.BuildFlagsFingerprint = snap.WithToolchain(resolveBuildFlagsFingerprint(snap, o.BuildFlagsFingerprint))
	o.ToolchainFingerprint = withToolchain(o.ToolchainFingerprint, snap)

	start := time.Now()
	keys := newKeyTable(ctx, db)
	exp := newCASExportSource(ctx, cas, keys)
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depRead := newDepReader()
	keys.local.read = depRead
	depProvider := depcheck.NewProvider(depMeta, depcheck.Options{Cap: depcheck.RecommendedCap(nonRootCount(snap), o.Parallelism), Arch: snap.BuildContext().GOARCH, ReadFile: depRead})
	// Preserve package identity even if the provider evicts a dependency mid-run.
	depExp := depexport.NewCache(o.DepCAS, depMeta, depProvider, depexport.Options{BuildFlagsFingerprint: o.BuildFlagsFingerprint, MemoizeForRun: true})
	depExp.ReadThrough(depRead)
	gens := newCacheGenerations(o.DecodeCacheBudget, func() *cacheGeneration {
		fset := token.NewFileSet()
		cache := typecheck.NewCache()
		return &cacheGeneration{fset: fset, cache: cache, imp: typecheck.NewImporter(fset, exp, depExp, cache)}
	})
	return &indexRun{
		started: start, snap: snap, db: db, cas: cas, opts: o,
		keys: keys, exp: exp, depExp: depExp, gens: gens,
	}
}

// Build indexes the workspace in dependency order, checking at most
// opts.Parallelism packages at a time. Unchanged packages reuse their blobs.
//
// Cancellation and fingerprint errors fail the build. Individual package and
// batch errors count toward Stats.Errors and are repaired by later revalidation.
func Build(ctx context.Context, snap *graph.Snapshot, db *store.DB, cas *store.CAS, opts *Options) (Stats, error) {
	run := newIndexRun(ctx, snap, db, cas, opts)
	o := &run.opts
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
	run.depExp.Prefetch(ctx, dependencyImports(snap))

	var wg sync.WaitGroup
	for path := range sched.ready {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			defer sched.finish(path)

			done := run.buildOne(ctx, slots, path, results)
			if o.Progress != nil {
				o.Progress(done, total)
			}
		}(path)
	}
	wg.Wait()

	results.flush()
	stats, err := results.result()
	stats.Elapsed = time.Since(run.started)
	stats.CacheGenerations = run.gens.count()
	stats.PeakHeapBytes = heap.stopAndPeak()
	log.Printf("index: peak live heap %d MiB; decode cache %d generation(s), current generation %d MiB decoded (budget %d MiB)",
		stats.PeakHeapBytes>>20, stats.CacheGenerations, run.gens.currentBytes()>>20, o.DecodeCacheBudget>>20)
	if err == nil {
		// A canceled build must not validate the database for this toolchain.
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

// buildOne acquires a slot before pinning a generation, as other jobs
// may rotate the cache while this one waits.
func (r *indexRun) buildOne(ctx context.Context, slots chan struct{}, path string, results *buildResults) int {
	if err := acquire(ctx, slots); err != nil {
		return results.recordFatal(err)
	}
	outcome, skipped, typeChecked, err := r.processUnitRecovered(ctx, path, readFileDisk, true)
	<-slots
	if err == nil && r.opts.Recorded != nil {
		if report := recorded(r.db, path, outcome); report != nil {
			r.opts.Recorded(report)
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

// processUnitRecovered isolates package panics and prevents dependents
// from using stale keys after a failure.
func (r *indexRun) processUnitRecovered(ctx context.Context, path string, reader FileReader, trustStat bool) (outcome *unitOutcome, skipped, typeChecked bool, err error) {
	gen := r.gens.acquire()
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("index: panic processing package %s: %v\n%s", path, rec, debug.Stack())
			outcome, skipped, typeChecked = nil, false, false
			err = fmt.Errorf("index: panic processing package %s: %v", path, rec)
		}
		if err != nil {
			r.keys.fail(path, err)
		}
	}()
	return r.processUnit(ctx, gen, path, reader, trustStat)
}
