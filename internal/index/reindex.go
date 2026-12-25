package index

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"time"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// FileReader reads a file's content, e.g. from disk or an editor overlay.
type FileReader func(path string) ([]byte, error)

// Reindex re-resolves changedPkg (read through reader, so unsaved editor
// state is honored) via [processUnit], then walks its reverse-dependency
// closure (snap.ClosureUnits) in topological order doing the same. Nothing
// beyond this needs to decide whether to "propagate": each hop
// independently resolves its own combined blob key from its own content
// plus its direct dependencies' current export hashes (see the package
// doc), so a hop whose own inputs did not actually change is a no-op skip —
// exactly the same soundness property Build now shares, and the same
// early-cutoff behavior this function has always had (a body-only edit
// changes changedPkg's own content but not its export data, so nothing
// downstream of it ever needs revisiting; a signature change does, and
// each further hop cuts off the same way in turn).
func Reindex(ctx context.Context, snap *graph.Snapshot, db *store.DB, cas *store.CAS, changedPkg string, reader FileReader, opts *Options) (Stats, error) {
	// o is Reindex's own private, defaulted copy of *opts — see Build's
	// identical comment for why (gocritic hugeParam: &o is threaded through
	// the call chain in place of a second Options parameter copy per hop).
	o := opts.withDefaults()
	o.BuildFlagsFingerprint = resolveBuildFlagsFingerprint(snap, o.BuildFlagsFingerprint)
	start := time.Now()

	if _, ok := snap.Package(changedPkg); !ok {
		return Stats{}, fmt.Errorf("index: reindex: unknown package %s", changedPkg)
	}

	// gen orders this call's writes against every other concurrent Reindex
	// call against db (see genTable's doc): assigned once, up front, and
	// handed to every write this call attempts, exactly like
	// check.Engine.nextGen assigns one generation per recheck attempt before
	// it starts reading content.
	gt := genTableFor(db)
	gen := gt.nextGen()

	keys := newKeyTable(ctx, db)
	exp := newCASExportSource(ctx, cas, keys)
	// See Build's identical comments: depExp replaces the removed
	// graph.Snapshot.ExportFile path for non-root dependency resolution,
	// depProvider's cap is sized via depcheck.RecommendedCap to bound worst-
	// case memory independent of workspace size, while still giving a
	// closure walk that touches many packages in one Reindex call enough
	// headroom to avoid LRU thrashing, and MemoizeForRun closes the
	// cross-call identity-split window that same LRU's own eviction can
	// otherwise leave open across this one call's own separate top-level
	// resolutions (see depexport.Cache's own doc).
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depProvider := depcheck.NewProvider(depMeta, depcheck.Options{Cap: depcheck.RecommendedCap(nonRootCount(snap), o.Parallelism)})
	depExp := depexport.NewCache(o.DepCAS, depMeta, depProvider, depexport.Options{BuildFlagsFingerprint: o.BuildFlagsFingerprint, MemoizeForRun: true})
	// gens rotates the shared (fset, typecheck.Cache) pair by decoded bytes
	// exactly like Build's own does (see cacheGenerations' doc); acquired
	// once per reindexOne call below, since Reindex's own closure walk is
	// single-threaded and so needs no per-call synchronization beyond that.
	gens := newCacheGenerations(o.DecodeCacheBudget, func() *cacheGeneration {
		fset := token.NewFileSet()
		cache := typecheck.NewCache()
		return &cacheGeneration{fset: fset, cache: cache, imp: typecheck.NewImporter(fset, exp, depExp, cache)}
	})

	var stats Stats
	// trustStat=false: reader may be an editor overlay whose content
	// differs from disk while disk's own stat stays untouched (see
	// processUnit's doc).
	if _, err := reindexOne(ctx, gens, exp, db, cas, keys, snap, &o, changedPkg, reader, false, gt, gen, &stats); err != nil {
		stats.Elapsed = time.Since(start)
		stats.CacheGenerations = gens.count()
		return stats, err
	}

	var firstErr error
	for _, path := range orderedReverseClosure(snap, changedPkg) {
		if err := ctx.Err(); err != nil {
			firstErr = errors.Join(firstErr, err)
			break
		}
		// trustStat=true: every closure hop is always read from disk.
		fatal, err := reindexOne(ctx, gens, exp, db, cas, keys, snap, &o, path, readFileDisk, true, gt, gen, &stats)
		if err != nil {
			firstErr = errors.Join(firstErr, err)
			if fatal {
				// A broken db would make every remaining hop's own
				// persist attempt fail identically (see reindexOne's
				// doc); stop instead of burning CPU re-type-checking the
				// rest of the closure against it for nothing, the same
				// distinction Build's own fatal path draws (see
				// buildResults.flushPendingLocked).
				break
			}
		}
	}
	stats.Elapsed = time.Since(start)
	stats.CacheGenerations = gens.count()
	return stats, firstErr
}

// orderedReverseClosure returns every package (other than changedPkg
// itself) that transitively imports it, in the snapshot's topological
// order — the order processUnit's dependency-key lookups require.
func orderedReverseClosure(snap *graph.Snapshot, changedPkg string) []string {
	closureSet := make(map[string]bool)
	for _, p := range snap.ClosureUnits(changedPkg) {
		closureSet[p] = true
	}
	var ordered []string
	for _, p := range snap.Order {
		if p != changedPkg && closureSet[p] {
			ordered = append(ordered, p)
		}
	}
	return ordered
}

// reindexOne resolves path via processUnitRecovered and persists its
// outcome (if any), updating stats. It distinguishes two error sources,
// mirroring Build's own fatal-vs-per-package split (see
// [buildResults.record] and [buildResults.flushPendingLocked]):
//   - a processUnitRecovered failure — path's own parse/type-check/facts
//     error, or a recovered panic from a type-checker edge case facts
//     extraction does not yet handle — is one package's problem: it counts
//     toward stats.Errors and is returned non-fatal (fatal=false), so
//     Reindex's closure walk keeps going past it exactly as before. A panic
//     is folded into this same case rather than treated as fatal because
//     its cause is specific to path's own source, not to db or any package
//     downstream of it — exactly the distinction Build's own recovery
//     draws for the very same panic (see processUnitRecovered's doc).
//   - a db.PutUnit failure means db can no longer be trusted to accept any
//     further write this run; it is returned fatal (fatal=true) so the
//     caller can stop the closure walk instead of re-type-checking every
//     remaining package only to hit the same broken store again.
//
// A persist failure for the pointer-only refresh path stays best-effort,
// not fatal — see [buildResults.flushPtrsLocked]'s identical rationale.
//
// gen is this Reindex call's own write-ordering generation (see genTable's
// doc, distinct from cacheGenerations' decode-cache generations gens itself
// rotates through); gt gates both persist branches below against it, so a
// write from an older, slower-to-complete Reindex call for path never
// clobbers one a newer call already committed.
func reindexOne(ctx context.Context, gens *cacheGenerations, exp *casExportSource, db *store.DB, cas *store.CAS, keys *keyTable, snap *graph.Snapshot, opts *Options, path string, reader FileReader, trustStat bool, gt *genTable, gen uint64, stats *Stats) (fatal bool, err error) {
	cg := gens.acquire()
	outcome, skipped, typeChecked, err := processUnitRecovered(ctx, cg.fset, cg.imp, exp, snap, db, cas, keys, opts, path, reader, trustStat)
	if err != nil {
		stats.Errors++
		// What was recorded may no longer hold. A write that fails here fails
		// again where the next package is persisted.
		if ctx.Err() == nil && gt.tryCommit(store.Hash(path), gen) {
			_ = db.DeleteReport(store.Hash(path))
		}
		return false, fmt.Errorf("index: reindex: %s: %w", path, err)
	}
	if skipped {
		stats.Skipped++
	} else {
		stats.Processed++
		stats.Changed = append(stats.Changed, path)
		if typeChecked {
			stats.TypeChecked++
		}
	}
	if outcome == nil {
		return false, nil
	}
	if !gt.tryCommit(outcome.pkgHash, gen) {
		// A later Reindex call already committed a write for path; this
		// call's own result is stale with respect to it and must not
		// overwrite what that call wrote.
		return false, nil
	}
	if outcome.entry != nil {
		if err := db.PutUnit(outcome.entry); err != nil {
			stats.Errors++
			return true, fmt.Errorf("index: reindex: persist %s: %w", path, err)
		}
	}
	if outcome.ptrRefresh != nil {
		_ = db.PutUnitPointersBatch(map[uint64]store.UnitPointer{outcome.pkgHash: *outcome.ptrRefresh})
	}
	return false, nil
}
