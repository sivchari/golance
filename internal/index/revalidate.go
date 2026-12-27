package index

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// PackageChanged is CompareStale for a single package, for a caller that
// only needs a cheap answer for one specific root package — e.g.
// internal/server's didOpen-time self-heal — rather than fanning out over
// the whole workspace. It costs one [store.DB.BuildFingerprint] read, one
// [store.DB.GetUnit] read, stat-based hashing of path's own files only, and
// (see packageChanged's doc) one [store.CAS.Has] stat of path's own
// recorded blob; it never touches any other package's files or blobs.
//
// The whole-database build-fingerprint check runs first, exactly as in
// CompareStale: if it is missing or does not match toolchainFP, PackageChanged
// reports true without even looking path up in snap, since nothing recorded
// in db could be trusted regardless of what path's own state turns out to
// be.
//
// path must name a root package known to snap (see
// [graph.Snapshot.Package]); an unknown path is a caller bug — asking about
// a package that does not exist in the current workspace graph — and is
// reported as an error rather than as "changed". A path that snap does know
// about but db has never recorded a [store.UnitPointer] for (e.g. a
// newly-added package) does report true, via the same path packageChanged
// already takes for that case.
func PackageChanged(ctx context.Context, snap *graph.Snapshot, db *store.DB, path, toolchainFP, buildFlagsFP string, relative bool) (bool, error) {
	return singlePackageChanged(ctx, snap, db, path, toolchainFP, buildFlagsFP, relative, false)
}

// PackageExportChanged is PackageChanged for a caller about to reuse path's
// recorded export data: a change in a dependency's mutable directory does not
// count. Export data only refers to such a dependency's declarations, and
// whoever decodes it supplies their current form by loading that dependency
// first. Nor does a change of path's own files that leaves what they declare as
// recorded (see [store.UnitPointer].DeclHash); the positions in the export data
// are then those of the files as recorded.
func PackageExportChanged(ctx context.Context, snap *graph.Snapshot, db *store.DB, path, toolchainFP, buildFlagsFP string, relative bool) (bool, error) {
	return singlePackageChanged(ctx, snap, db, path, toolchainFP, buildFlagsFP, relative, true)
}

// singlePackageChanged is PackageChanged and PackageExportChanged (exportOnly).
func singlePackageChanged(ctx context.Context, snap *graph.Snapshot, db *store.DB, path, toolchainFP, buildFlagsFP string, relative, exportOnly bool) (bool, error) {
	toolchainFP = withToolchain(toolchainFP, snap)
	fp, err := db.BuildFingerprint()
	notFound := errors.Is(err, store.ErrNotFound)
	if err != nil && !notFound {
		return false, fmt.Errorf("index: packagechanged: read build fingerprint: %w", err)
	}
	if notFound || fp != toolchainFP {
		return true, nil
	}

	pkg, ok := snap.Package(path)
	if !ok {
		return false, fmt.Errorf("index: packagechanged: unknown package %s", path)
	}

	cas, err := blobCAS(db)
	if err != nil {
		return false, err
	}

	keys := newKeyTable(ctx, db)
	buildFlagsFP = snap.WithToolchain(resolveBuildFlagsFingerprint(snap, buildFlagsFP))
	return packageChanged(ctx, db, cas, keys, snap, pkg, path, toolchainFP, buildFlagsFP, snap.Dir(), relative, exportOnly)
}

// blobCAS opens the *store.CAS db's own [store.UnitPointer.BlobKey] values
// resolve against, via [store.DB.CASDir] — the association cmd/golance's
// indexer subprocess records right before every [Build] call runs (see its
// own buildIndex), so any db packageChanged is ever usefully called against
// in production already has it by the time this runs. cas is nil (ok, no
// error) when db has no recorded CAS directory at all — a db that predates
// [store.DB.PutCASDir] or a caller (typically a test) that built one
// without ever calling it — so packageChanged can fall back to its
// pre-existing, blob-existence-blind comparison instead of erroring a
// widely called exported function for a state production code never
// actually leaves a database in.
func blobCAS(db *store.DB) (*store.CAS, error) {
	dir, err := db.CASDir()
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("index: revalidate: read CAS directory: %w", err)
	}
	cas, err := store.OpenCAS(dir)
	if err != nil {
		return nil, fmt.Errorf("index: revalidate: open CAS directory %s: %w", dir, err)
	}
	return cas, nil
}

// CompareStale returns the sorted import paths of the packages of snap that
// [Build] would have to parse or type-check again: every schedulable package
// (see schedulableRoot) whose [store.UnitPointer] is missing, whose content or a
// direct dependency's exported API has changed (see the package doc), or whose
// blob is gone from the CAS. relative must match the Options.RelativePaths db
// was built with. An empty buildFlagsFP defaults to snap's own, as it does for
// Build.
//
// wholeDBStale reports that db's build fingerprint is missing or is not
// toolchainFP's, so nothing in it can be compared against and stale is nil.
// Only a full Build resolves that: ReindexPackages never writes the
// fingerprint.
//
// CompareStale writes nothing to db and only stats the CAS, so it is safe beside
// queries and reindexing on the same handle. The file stats worth recording in
// db are returned for the caller to write. Packages are compared at a higher
// fan-out than Build's, since the work is bound by I/O.
func CompareStale(ctx context.Context, snap *graph.Snapshot, db *store.DB, toolchainFP, buildFlagsFP string, relative bool) (stale []string, wholeDBStale bool, refresh *StatRefresh, err error) {
	refresh = &StatRefresh{db: db}
	buildFlagsFP = resolveBuildFlagsFingerprint(snap, buildFlagsFP)
	toolchainFP, buildFlagsFP = withToolchain(toolchainFP, snap), snap.WithToolchain(buildFlagsFP)
	// Cheap whole-database short-circuit: if db was never fully built under
	// the running toolchain at all (see index.Build's PutBuildFingerprint),
	// every package needs rechecking, so there is no point fanning out a
	// per-package comparison that would find exactly that. A genuine read
	// error (as opposed to store.ErrNotFound, the expected not-yet-built
	// state) is not the same thing and must propagate, so the caller's own
	// conservative fallback (keep serving what is already open rather than
	// force a rebuild on a transient error — see
	// internal/server.indexNeedsRebuild) applies instead of masking the
	// error as "everything changed."
	fp, err := db.BuildFingerprint()
	notFound := errors.Is(err, store.ErrNotFound)
	if err != nil && !notFound {
		return nil, false, refresh, fmt.Errorf("index: revalidate: read build fingerprint: %w", err)
	}
	// notFound and a genuine fingerprint mismatch both mean the same thing
	// here: nothing trustworthy to compare packages against, so report the
	// whole database stale without a per-package fan-out.
	if notFound || fp != toolchainFP {
		return nil, true, refresh, nil
	}

	cas, err := blobCAS(db)
	if err != nil {
		return nil, false, refresh, err
	}

	root := snap.Dir()
	keys := newKeyTable(ctx, db)
	keys.refresh = refresh
	slots := make(chan struct{}, max(1, runtime.NumCPU()*2))
	var mu sync.Mutex
	var firstErr firstErrRecorder
	var wg sync.WaitGroup
	for path, pkg := range snap.Packages {
		if !schedulableRoot(snap, pkg) || (len(pkg.GoFiles) == 0 && len(testFilesInPackage(pkg, readFileDisk)) == 0) {
			continue
		}
		wg.Add(1)
		go func(path string, pkg *graph.Package) {
			defer wg.Done()
			if err := acquire(ctx, slots); err != nil {
				firstErr.record(err)
				return
			}
			defer func() { <-slots }()

			pkgChanged, err := packageChanged(ctx, db, cas, keys, snap, pkg, path, toolchainFP, buildFlagsFP, root, relative, false)
			if err != nil {
				firstErr.record(err)
				return
			}
			if pkgChanged {
				mu.Lock()
				stale = append(stale, path)
				mu.Unlock()
			}
		}(path, pkg)
	}
	wg.Wait()
	if err := firstErr.get(); err != nil {
		return nil, false, refresh, err
	}
	sort.Strings(stale)
	return stale, false, refresh, nil
}

// packageChanged reports whether pkg differs from what db last recorded for
// it, without writing anything: a missing pointer, a toolchain fingerprint
// mismatch, a dependency that has never been indexed at all, a recomputed
// combined key ([computeUnitKey]) that no longer matches the stored
// [store.UnitPointer].BlobKey — the common case — or, the same gap
// processUnit's own unchanged fast path closes on the write side (see its
// doc), a BlobKey that still matches but whose blob cas no longer has (e.g.
// swept by a [store.CAS.GC] pass whose mark set could not read this
// database in time). cas may be nil (see [blobCAS]'s doc for when and why),
// in which case that last check is skipped rather than erroring.
func packageChanged(ctx context.Context, db *store.DB, cas *store.CAS, keys *keyTable, snap *graph.Snapshot, pkg *graph.Package, path, toolchainFP, buildFlagsFP, root string, relative, exportOnly bool) (bool, error) {
	old, err := db.GetUnit(ctx, store.Hash(path))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, fmt.Errorf("index: revalidate: get unit for %s: %w", path, err)
	}
	if old.ToolchainFingerprint != toolchainFP {
		return true, nil
	}

	// effectiveFiles must mirror processUnit's own file set exactly (see
	// testFilesInPackage's doc): otherwise a stat/content-hash comparison
	// against pkg.GoFiles alone would never match what Build last recorded
	// for a package with in-package test files (its stored Files/
	// ContentHash always cover them too), making CompareStale report every
	// such package as changed on every call regardless of whether anything
	// actually did. Always disk-based (readFileDisk): unlike ReindexPackages,
	// CompareStale never runs against an editor overlay.
	testFiles := testFilesInPackage(pkg, readFileDisk)
	effectiveFiles := keyFiles(snap, pkg, testFiles, readFileDisk)

	ownHash, found, err := comparedHash(keys, &old, effectiveFiles, buildFlagsFP, root, relative)
	if err != nil {
		return false, err
	}

	var deps []depExportEntry
	for _, imp := range directDepImports(snap, pkg) {
		rec, ok := keys.get(imp)
		if !ok {
			return true, nil // a dependency that has never been indexed at all: conservatively report changed.
		}
		deps = append(deps, depExportEntry{path: imp, exportHash: rec.apiHash()})
	}
	deps = append(deps, keys.versionEntry(pkg))
	if rules, ok := ruleEntry(snap, pkg); ok {
		deps = append(deps, rules)
	}

	recorded := old.BlobKey
	if exportOnly {
		if old.SourceKey != 0 {
			recorded = old.SourceKey
		}
	} else {
		deps = append(deps, keys.local.entries(snap, pkg, buildFlagsFP, root, relative)...)
	}

	declares := func() uint64 { return declarationHash(pkg, testFiles, readFileDisk) }
	if !recordHolds(&old, recorded, ownHash, deps, exportOnly, declares) || cas != nil && !cas.Has(old.BlobKey) {
		return true, nil
	}
	if found != nil && ownHash == old.ContentHash {
		keys.refresh.add(store.Hash(path), &old, found)
	}
	return false, nil
}

// recordHolds reports whether recorded, the key of old, still describes a
// package whose files hash to ownHash and whose dependencies are now deps.
// declares returns the package's DeclHash as it is now.
func recordHolds(old *store.UnitPointer, recorded, ownHash uint64, deps []depExportEntry, exportOnly bool, declares func() uint64) bool {
	if computeUnitKey(ownHash, deps) == recorded {
		return true
	}
	// Export data holds no function body: it is still right while the
	// dependencies are the recorded ones and the files declare what they did.
	return exportOnly && old.DeclHash != 0 && computeUnitKey(old.ContentHash, deps) == recorded && declares() == old.DeclHash
}

// comparedHash returns the content hash to compare against old: old's own if
// the stats of files show them unchanged, the hash of what they hold now
// otherwise. found is then the stats to record instead of old.Files, nil unless
// the run records them.
func comparedHash(keys *keyTable, old *store.UnitPointer, files []string, buildFlagsFP, root string, relative bool) (ownHash uint64, found []store.FileStat, err error) {
	if len(old.Files) > 0 && filesStatMatch(files, old.Files, root, relative) {
		return old.ContentHash, nil, nil
	}
	// Taken before the content is read: a file changed meanwhile then differs
	// from what is recorded and is read again.
	if keys.refresh != nil {
		if stats, statErr := statFiles(files, root, relative); statErr == nil {
			found = proven(stats, time.Now())
		}
	}
	ownHash, err = contentHash(files, buildFlagsFP, hashReader, root, relative)
	return ownHash, found, err
}

// firstErrRecorder keeps the first non-nil error reported to it by any
// number of concurrent goroutines.
type firstErrRecorder struct {
	mu  sync.Mutex
	err error
}

func (r *firstErrRecorder) record(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = err
	}
}

func (r *firstErrRecorder) get() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}
