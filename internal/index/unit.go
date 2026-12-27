package index

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"log"
	"runtime/debug"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// parseMode is the parser mode used for every package file: full comments
// (needed for Doc extraction) without the legacy ast.Object resolution
// pass, which type-checking makes redundant.
const parseMode = parser.ParseComments | parser.AllErrors | parser.SkipObjectResolution

// unitOutcome is what [processUnit] computed for one package, for the
// caller (Build's worker, or ReindexPackages's per-hop step) to persist.
// Exactly one of entry/ptrRefresh is non-nil, or neither — the latter
// meaning nothing at all needs writing (a genuine no-op skip).
type unitOutcome struct {
	pkgHash    uint64
	entry      *store.UnitEntry   // blob key changed (CAS hit or a fresh type-check): write via PutUnitsBatch
	ptrRefresh *store.UnitPointer // key unchanged but the stat snapshot needs refreshing: write via PutUnitPointersBatch
	incomplete bool               // a fresh type-check produced this entry with real errors (see checkResult.Incomplete); never set for a CAS hit or a stat-only refresh
	firstError string             // sample error for the Incomplete log line (see checkResult.FirstError)
}

// processUnit resolves path's current combined blob key against snap and
// keys, and brings db/cas up to date if it changed: a stat-only fast path
// when nothing looks touched, a CAS hit when this exact (own content,
// dependency API) combination was already built before, or a real
// parse/type-check otherwise. It is the shared core behind both Build (via
// the dependency-ordered scheduler) and ReindexPackages (via the reverse-dependency
// closure walk) — see the package doc for the key composition that makes
// this sound for both.
//
// The stat-only fast path additionally requires cas.Has(old.BlobKey): a
// recorded key matching what db already has proves db's own bookkeeping is
// self-consistent, never that the blob it names still exists in cas — a
// [store.CAS.GC] pass whose mark set could not read this database in time
// (see its own safety doc) can sweep it out from under an otherwise
// untouched package. Without this check that package would report
// "unchanged" forever while every read of it failed, since nothing else
// ever re-examines a key that already matches. The check costs one extra
// os.Stat per package on an otherwise stat-only path (see [store.CAS.Has]);
// that is deliberately not cached here — see the package doc if a
// benchmark ever shows it matters enough to.
//
// It calls keys.set for path on success (see keyTable's own doc) so a
// dependent processed later in the same topologically-ordered run can find
// it. A non-nil err here never calls keys.set — this
// function's sole caller, processUnitRecovered, is instead responsible for
// calling keys.fail for path in that case (see its own doc), so the
// resulting "exactly one of set or fail" invariant holds regardless of
// which of processUnit's several error-return sites is hit, without each
// of them having to remember to do it individually.
//
// reader is used only to read goFiles' content when a content-hash
// recompute or a real type-check is needed — ReindexPackages passes an overlay
// reader for the package the caller knows changed, and disk reads for
// everything else; Build always passes disk reads.
//
// trustStat controls whether the on-disk (size, mtime) stat fast path may
// be trusted at all: it compares against the filesystem directly
// (os.Stat), which is only meaningful when reader also reads from disk.
// Build and ReindexPackages's closure hops both pass true (their reader is always
// readFileDisk); ReindexPackages passes false for the package it already knows
// changed, since that call's reader may be an editor overlay whose content
// differs from disk while disk's own stat stays untouched — trusting stat
// there would silently skip a genuinely edited-but-unsaved package.
func processUnit(ctx context.Context, fset *token.FileSet, imp *typecheck.Importer, exp *casExportSource, snap *graph.Snapshot, db *store.DB, cas *store.CAS, keys *keyTable, opts *Options, path string, reader FileReader, trustStat bool) (outcome *unitOutcome, skipped, typeChecked bool, err error) {
	pkg := snap.Packages[path]
	pkgHash := store.Hash(path)
	root := snap.Dir()

	src := newSources(reader)
	reader = src.read

	// testFiles are pkg's in-package _test.go files (see
	// testFilesInPackage's doc); effectiveFiles is the full set every
	// stat/content-hash comparison and, ultimately, checkOnePackage's facts
	// pass below indexes for this unit. checkOnePackage still receives
	// pkg.GoFiles and testFiles separately: its own export-data pass must
	// stay derived from pkg.GoFiles alone (see its doc).
	testFiles := testFilesInPackage(pkg, reader)
	effectiveFiles := effectiveGoFiles(pkg.GoFiles, testFiles)
	if len(effectiveFiles) == 0 {
		// go/packages reports root packages with no files of their own: the
		// base package of a directory that holds only an external "_test"
		// package. There is nothing to type-check or index.
		keys.set(path, unitKeyRecord{})
		return nil, true, false, nil
	}
	effectiveFiles = keyFiles(snap, pkg, testFiles, reader)

	old, oldErr := db.GetUnit(ctx, pkgHash)
	haveOld := oldErr == nil
	trusted := haveOld && old.ToolchainFingerprint == opts.ToolchainFingerprint

	statOK := statsProve(trustStat, trusted, effectiveFiles, old.Files, root, opts.RelativePaths)
	ownHash, err := resolveOwnHash(effectiveFiles, opts, reader, root, statOK, old.ContentHash)
	if err != nil {
		return nil, false, false, err
	}

	combined, sourceKey, err := unitKeys(snap, keys, pkg, ownHash, opts, root)
	if err != nil {
		return nil, false, false, err
	}
	defer func() {
		setSourceKey(outcome, sourceKey)
		// Read at exit: a miss reads the content again.
		setDeclHash(outcome, &old, trusted, ownHash, pkg, testFiles, reader)
	}()

	if trusted && combined == old.BlobKey && cas.Has(old.BlobKey) {
		return unchangedOutcome(pkgHash, path, &old, effectiveFiles, src, opts, root, statOK, trustStat, keys), true, false, nil
	}

	// The combined key differs from what was last recorded, there is no
	// trusted previous pointer at all, or old.BlobKey matched but its own
	// blob is gone from cas (see the cas.Has check above): try the CAS
	// first. A hit needs no type-check — this exact content-plus-
	// dependency-API combination was already built before, e.g. switching
	// back to a previously-visited branch (this is the common, fast-path
	// case; see the package doc) — except in the dangling-pointer case,
	// where combined == old.BlobKey but the blob itself is missing, so this
	// is always a miss there and falls through to a genuine re-type-check
	// below, rewriting the same key's blob.
	if blob, ok, err := cas.Get(ctx, combined); err != nil {
		return nil, false, false, err
	} else if ok {
		outcome, err := casHitOutcome(pkgHash, path, combined, ownHash, blob, opts, exp, keys)
		if err != nil {
			return nil, false, false, err
		}
		// The blob's own stats are of whichever checkout stored it.
		outcome.entry.Pointer.Files = hitFiles(src, effectiveFiles, &old, opts, root, statOK, trustStat)
		return outcome, false, false, nil
	}

	// Miss: nobody has ever built this exact combination. Actually
	// parse/type-check it.
	if statOK {
		// Only now is the content read: what is recorded has to describe
		// the bytes checked.
		ownHash, combined, sourceKey, err = readKeys(snap, keys, pkg, effectiveFiles, opts, reader, root)
	}
	if err != nil {
		return nil, false, false, err
	}
	settings := checkSettings{subject: subjectLoader(fset, snap, pkg, reader), arch: snap.BuildContext().GOARCH, declaring: snap.DeclaringPath}
	outcome, err = checkAndStoreOutcome(fset, imp, snap, cas, exp, keys, pkgHash, path, pkg, testFiles, effectiveFiles, settings, combined, ownHash, opts, src, root, trustStat)
	if err != nil {
		return nil, false, false, err
	}
	return outcome, false, true, nil
}

// statsProve reports whether the recorded stats alone show files unchanged:
// trustStat says the files are read from disk (see processUnit) and trusted
// that the record was made by this toolchain.
func statsProve(trustStat, trusted bool, files []string, recorded []store.FileStat, root string, relative bool) bool {
	return trustStat && trusted && len(recorded) > 0 && filesStatMatch(files, recorded, root, relative)
}

// hitFiles returns the stats to record for a unit found in the CAS, nil if
// there are none that would prove anything.
func hitFiles(src *sources, files []string, old *store.UnitPointer, opts *Options, root string, statOK, trustStat bool) []store.FileStat {
	if statOK {
		return old.Files
	}
	if !trustStat {
		return nil
	}
	stats, err := src.stats(files, root, opts.RelativePaths)
	if err != nil {
		return nil
	}
	return stats
}

// readKeys returns pkg's content hash and unit keys over files as reader has
// them.
func readKeys(snap *graph.Snapshot, keys *keyTable, pkg *graph.Package, files []string, opts *Options, reader FileReader, root string) (ownHash, key, sourceKey uint64, err error) {
	ownHash, err = contentHash(files, opts.BuildFlagsFingerprint, reader, root, opts.RelativePaths)
	if err != nil {
		return 0, 0, 0, err
	}
	key, sourceKey, err = unitKeys(snap, keys, pkg, ownHash, opts, root)
	return ownHash, key, sourceKey, err
}

// unitKeys returns pkg's unit key and, if the key covers dependencies in
// mutable directories, the key without them (see
// [store.UnitPointer].SourceKey), which is otherwise 0.
func unitKeys(snap *graph.Snapshot, keys *keyTable, pkg *graph.Package, ownHash uint64, opts *Options, root string) (key, sourceKey uint64, err error) {
	deps, err := directDepExports(snap, keys, pkg)
	if err != nil {
		return 0, 0, err
	}
	deps = append(deps, keys.versionEntry(pkg))
	if rules, ok := ruleEntry(snap, pkg); ok {
		deps = append(deps, rules)
	}
	local := keys.local.entries(snap, pkg, opts.BuildFlagsFingerprint, root, opts.RelativePaths)
	if len(local) == 0 {
		return computeUnitKey(ownHash, deps), 0, nil
	}
	return computeUnitKey(ownHash, append(deps, local...)), computeUnitKey(ownHash, deps), nil
}

// setSourceKey records sourceKey on the unit pointer outcome is about to
// write, if it writes one. A refreshed pointer keeps the one it had.
func setSourceKey(outcome *unitOutcome, sourceKey uint64) {
	if outcome != nil && outcome.entry != nil {
		outcome.entry.Pointer.SourceKey = sourceKey
	}
}

// setDeclHash records what pkg declares on the unit pointer outcome is about
// to write, if it writes one. old's is taken over if old is trusted and ownHash
// is of the content it was derived from.
func setDeclHash(outcome *unitOutcome, old *store.UnitPointer, trusted bool, ownHash uint64, pkg *graph.Package, testFiles []string, reader FileReader) {
	if outcome == nil || outcome.entry == nil {
		return
	}
	if trusted && old.ContentHash == ownHash && old.DeclHash != 0 {
		outcome.entry.Pointer.DeclHash = old.DeclHash
		return
	}
	outcome.entry.Pointer.DeclHash = declarationHash(pkg, testFiles, reader)
}

// resolveOwnHash returns pkg's own content hash: the already-recorded
// old.ContentHash when statOK confirms nothing on disk has moved, or a
// fresh recompute through reader otherwise. goFiles is the unit's full
// effective file set (see effectiveGoFiles).
func resolveOwnHash(goFiles []string, opts *Options, reader FileReader, root string, statOK bool, oldContentHash uint64) (uint64, error) {
	if statOK {
		return oldContentHash, nil
	}
	return contentHash(goFiles, opts.BuildFlagsFingerprint, reader, root, opts.RelativePaths)
}

// unchangedOutcome handles the case where the combined key still matches
// what db last recorded for path: nothing needs writing except possibly a
// refreshed stat snapshot, and the package is always skipped either way.
// effectiveFiles is the unit's full effective file set (see
// effectiveGoFiles).
func unchangedOutcome(pkgHash uint64, path string, old *store.UnitPointer, effectiveFiles []string, src *sources, opts *Options, root string, statOK, trustStat bool, keys *keyTable) *unitOutcome {
	keys.set(path, unitKeyRecord{blobKey: old.BlobKey, exportHash: old.ExportHash})
	if statOK {
		return nil
	}
	if !trustStat {
		// The content hash (computed through reader, possibly an editor
		// overlay) confirmed nothing changed, but disk's own stat cannot
		// be trusted here (see processUnit's trustStat doc): recording a
		// disk-based Files snapshot now, while reader's content might
		// still differ from disk, could make a later disk-trusting Build
		// wrongly skip a package whose real disk content has diverged.
		// Leave the existing pointer (and its Files) untouched; the only
		// cost is one future content-hash recheck instead of a stat-only
		// skip, never correctness.
		return nil
	}
	// The content-hash fallback confirmed nothing changed; refresh the
	// stat snapshot so a later run can skip by stat alone again.
	files, sErr := src.stats(effectiveFiles, root, opts.RelativePaths)
	if sErr != nil {
		return nil
	}
	refreshed := *old
	refreshed.Files = files
	return &unitOutcome{pkgHash: pkgHash, ptrRefresh: &refreshed}
}

// casHitOutcome decodes a CAS hit for combined and folds it into the
// outcome processUnit returns, recording path's export in exp and its blob
// key in keys along the way.
func casHitOutcome(pkgHash uint64, path string, combined, ownHash uint64, blob []byte, opts *Options, exp *casExportSource, keys *keyTable) (*unitOutcome, error) {
	u, err := store.DecodeUnitBlob(blob)
	if err != nil {
		return nil, err
	}
	exp.Put(path, u.Export)
	eh := exportHashOf(u.Export, u.APIHash)
	keys.set(path, unitKeyRecord{blobKey: combined, exportHash: eh})
	pointer := store.UnitPointer{BlobKey: combined, ContentHash: ownHash, ExportHash: eh, ToolchainFingerprint: opts.ToolchainFingerprint, Files: u.Files}
	report, err := renameReport(u.Report, path)
	if err != nil {
		return nil, err
	}
	return &unitOutcome{pkgHash: pkgHash, entry: &store.UnitEntry{PkgHash: pkgHash, Pointer: pointer, Index: u.Index, Report: report}}, nil
}

// checkAndStoreOutcome type-checks pkg (plus testFiles, pkg's in-package
// _test.go files — see checkOnePackage's doc), writes the result to cas
// under combined, and folds it into the outcome processUnit returns.
func checkAndStoreOutcome(fset *token.FileSet, imp *typecheck.Importer, snap *graph.Snapshot, cas *store.CAS, exp *casExportSource, keys *keyTable, pkgHash uint64, path string, pkg *graph.Package, testFiles, ownFiles []string, settings checkSettings, combined, ownHash uint64, opts *Options, src *sources, root string, trustStat bool) (*unitOutcome, error) {
	reader := src.read
	// A directory holding only in-package test files is checked, exported
	// included, as those files: nothing but its own external test package can
	// import it, and that one sees exactly them.
	goFiles, extraFiles := includedGoFiles(pkg, reader), testFiles
	if len(goFiles) == 0 {
		goFiles, extraFiles = testFiles, nil
	}
	result, err := checkOnePackage(fset, imp, path, goFiles, extraFiles, reader, root, opts.RelativePaths, keys.goVersion(pkg), settings)
	if err != nil {
		return nil, err
	}
	// A disk-based stat snapshot is only trustworthy when reader itself
	// reads from disk (see processUnit's trustStat doc) — otherwise leave
	// Files nil, costing a future content-hash recheck instead of risking
	// a later disk-trusting Build wrongly skipping genuinely-changed
	// content.
	var files []store.FileStat
	if trustStat {
		if f, sErr := src.stats(ownFiles, root, opts.RelativePaths); sErr == nil {
			files = f
		}
	}
	if problems := check.RuleProblems(snap, pkg.ImportPath, check.ImportPaths(result.files)); len(problems) > 0 {
		result.report = result.told(problems)
	}
	report, err := encodeReport(&result.report)
	if err != nil {
		return nil, err
	}
	if err := cas.Put(combined, store.EncodeUnitBlob(&store.UnitBlob{Facts: result.Facts, Export: result.Export, APIHash: result.APIHash, Files: files, Index: result.Index, Report: report})); err != nil {
		return nil, err
	}
	exp.Put(path, result.Export)
	eh := exportHashOf(result.Export, result.APIHash)
	keys.set(path, unitKeyRecord{blobKey: combined, exportHash: eh})
	pointer := store.UnitPointer{BlobKey: combined, ContentHash: ownHash, ExportHash: eh, ToolchainFingerprint: opts.ToolchainFingerprint, Files: files}
	return &unitOutcome{pkgHash: pkgHash, entry: &store.UnitEntry{PkgHash: pkgHash, Pointer: pointer, Index: result.Index, Report: report}, incomplete: result.Incomplete, firstError: result.FirstError}, nil
}

// directDepExports returns pkg's direct workspace (root) dependencies'
// current contributions to its own [computeUnitKey] (see
// [unitKeyRecord.apiHash]), resolved through keys — walking both pkg.Imports
// and pkg.TestImports (an in-package test file's own extra imports, disjoint
// from Imports by construction — see graph.Package.TestImports's doc), so a
// package whose only edge to a dependency is through its own _test.go file
// still gets a combined key that changes when that contribution does; this
// is what actually makes [graph.Snapshot.ClosureUnits] walking it worth
// doing (see ReindexPackages's closure walk) rather than every visit resolving to
// an unchanged no-op. Dependency-ordered processing (Build's scheduler, or
// ReindexPackages's topologically-ordered closure walk) never asks for a dependency
// before it has itself finished this run — resolved and stable in db (if
// left untouched), freshly resolved (if touched), or, if it was touched but
// failed to resolve, explicitly recorded as such via keys.fail (see
// keyTable's own doc for why get must not fall back to db in that case).
// directDepImports already excludes any edge not itself covered by that
// guarantee (see its own doc), so the only way keys.get still reports a
// direct dependency unresolvable here is the failed-this-run case, and pkg
// must then also be reported as this run's own error rather than silently
// keyed against that dependency's stale prior state.
func directDepExports(snap *graph.Snapshot, keys *keyTable, pkg *graph.Package) ([]depExportEntry, error) {
	var deps []depExportEntry
	for _, imp := range directDepImports(snap, pkg) {
		rec, ok := keys.get(imp)
		if !ok {
			if failErr := keys.failure(imp); failErr != nil {
				return nil, fmt.Errorf("index: dependency %s of %s failed to resolve this run: %w", imp, pkg.ImportPath, failErr)
			}
			return nil, fmt.Errorf("index: dependency %s of %s has no recorded blob key (processed out of order?)", imp, pkg.ImportPath)
		}
		deps = append(deps, depExportEntry{path: imp, exportHash: rec.apiHash()})
	}
	return deps, nil
}

// directDepImports returns the import paths of pkg's direct workspace
// (root, non-empty) dependencies, folding in both pkg.Imports and
// pkg.TestImports (an in-package test file's own extra imports, disjoint
// from Imports by construction — see graph.Package.TestImports's doc) —
// the shared dependency set directDepExports and revalidate.go's
// packageChanged both need for their own key/staleness computation to
// recognize a dependency pkg reaches only through its own _test.go file
// (see graph.Snapshot.ClosureUnits' identical fold, the reverse direction
// of this same relationship).
//
// An edge snap.Before(imp, pkg.ImportPath) does not confirm — a TestImports
// edge caught in the rare legal test-only import cycle topoOrder's own
// fallback could not fully order (see its doc), e.g. two layers whose
// in-package tests import each other (a domain-usecase/infrastructure-style
// split) — is excluded here too, mirroring exactly which edges
// schedulableDepsOf treats as safe to wait on for scheduling. Without this,
// directDepExports could ask keys.get for a dependency the scheduler never
// guaranteed would be processed first, surfacing as a spurious "has no
// recorded blob key (processed out of order?)" error for both sides of the
// cycle even though neither package's own indexing is actually broken (see
// the package's fix history for the bug this closed). The cost is narrow
// and identical in kind to the scheduler's own: that one excluded
// dependency's export data never contributes to pkg's key, so an API change
// on the far side of such a cycle edge alone will not force pkg's
// reprocessing — a soundness gap already accepted for scheduling, now
// shared by key computation instead of contradicting it.
func directDepImports(snap *graph.Snapshot, pkg *graph.Package) []string {
	var out []string
	for _, imports := range [][]string{pkg.Imports, pkg.TestImports} {
		for _, imp := range imports {
			d, ok := snap.Packages[imp]
			if !ok || !d.Root || (len(d.GoFiles) == 0 && len(d.TestGoFiles) == 0) {
				continue // non-workspace or empty dependency: excluded from the key, see computeUnitKey's doc.
			}
			if !snap.Before(imp, pkg.ImportPath) {
				continue // see this function's own doc: an edge the scheduler itself would not wait on.
			}
			out = append(out, imp)
		}
	}
	return out
}

// checkResult bundles one package's freshly type-checked outputs.
type checkResult struct {
	Facts  []byte
	Export []byte
	// APIHash is the positionFreeHash of Export.
	APIHash uint64
	Index   store.PackageIndexEntries
	// Incomplete reports whether either type-check pass below (the
	// export-producing one, or the facts one when testFiles is non-empty)
	// reported at least one go/types error -- see checkOnePackage's own
	// doc for why an error here does not fail the whole package outright,
	// and Stats.Incomplete's doc for what an Incomplete package's facts
	// can and cannot be trusted for.
	Incomplete bool
	// FirstError is the first go/types error either pass reported when
	// Incomplete is true — a diagnostic sample for the per-package log line,
	// since the full error list is too noisy to persist.
	FirstError string
	// report is what either pass found wrong.
	report Report
	// files are those report is of.
	files []*ast.File
	// told type-checks the same files again, told of problems, the import rules'
	// among their imports, and returns what report is then.
	told func(problems map[string]check.ImportProblem) Report
}

// checkOnePackage parses goFiles (via readFile), type-checks them as
// pkgPath using imp, and extracts export data from that result exactly as
// before. If testFiles is non-empty (pkg's in-package _test.go files, see
// testFilesInPackage), it also runs a second, test-inclusive type-check —
// goFiles plus testFiles — and extracts facts from that result instead, so
// a test file's own definitions and its usages of the rest of the package
// are indexed too (mirroring internal/check.Engine, which has folded these
// in since v0.1.7 for hover/completion/inlay hints). When testFiles is
// empty this is exactly the single type-check checkOnePackage has always
// done; the extra pass only runs for packages that actually declare
// in-package test files.
//
// APIHash, which importers are keyed on, leaves positions out of account
// (see positionFreeHash).
//
// Export data is always derived from goFiles alone, deliberately never from
// the test-inclusive pass: a downstream importer never sees a package's
// test files (nothing ever imports them), so folding them into the
// type-check that produces Export would both leak test-only symbols into
// what importers see and change [store.UnitPointer].ExportHash on every
// test-only edit, forcing needless dependent rebuilds (see
// computeUnitKey's doc for why ExportHash soundness matters). This is the
// same test/non-test "variant" split gopls itself draws, applied minimally
// here: only the facts pass ever sees testFiles.
//
// checkOnePackage does not itself write anything: the returned checkResult
// is for the caller to fold into a [store.UnitBlob]. root and relative
// control whether the facts blob's file table stores paths relative to root
// (see Options.RelativePaths).
//
// Every error [typecheck.CheckPackage] reports for either pass is folded
// into checkResult.Incomplete rather than failing pkgPath outright: a
// dependency resolved through this run's Importer can itself be wrong for
// reasons outside pkgPath's own source (see internal/depcheck's package doc
// on why a non-root dependency is only ever declaration-checked, never
// compiler-verified), and go/types' own error recovery continues checking
// the rest of the file regardless -- so a handful of real errors, however
// their root cause, degrades to a still-mostly-usable facts/export pair
// rather than losing the package's index entry entirely. The cost of that
// leniency is real, though: go/types' recovery from an error can leave
// SPECIFIC expressions elsewhere in the very same file unresolved (no
// info.Uses entry at all, not merely a Typ[Invalid] one) — silently
// dropping the [store.Ref]s extractFacts would otherwise have recorded for
// them, with no per-position signal distinguishing "genuinely never
// referenced" from "this one specific reference was lost to error
// recovery." Incomplete is the closest signal available short of a full
// store-schema change to record which positions those were.
func checkOnePackage(fset *token.FileSet, imp *typecheck.Importer, pkgPath string, goFiles, testFiles []string, readFile func(string) ([]byte, error), root string, relative bool, goVersion string, settings ...checkSettings) (checkResult, error) {
	var set checkSettings
	if len(settings) > 0 {
		set = settings[0]
	}
	texts := make(map[string][]byte, len(goFiles)+len(testFiles))
	files, fileList, parseErrs := parseSources(fset, goFiles, readFile, texts)
	if len(files) == 0 {
		return checkResult{}, fmt.Errorf("index: no parseable files for %s", pkgPath)
	}

	options := []typecheck.Option{typecheck.WithGoVersion(goVersion), typecheck.WithArch(set.arch)}
	tpkg, info, errs := checkFiles(fset, files, pkgPath, imp, set.subject, options...)
	if tpkg == nil {
		return checkResult{}, fmt.Errorf("index: type-check %s produced no package", pkgPath)
	}

	factsTpkg, factsInfo := tpkg, info
	factsFiles, factsFileList := files, fileList
	incomplete := len(errs) > 0
	firstError := ""
	if incomplete {
		firstError = errs[0].Error()
	}

	// exportBlob is attempted from tpkg regardless of errs: go/types' error
	// recovery usually leaves the exported API's own declarations perfectly
	// usable even when SOME error was reported elsewhere in the file (an
	// unrelated import failure, a generic-interface-satisfaction mismatch in
	// a declaration nothing exported references, ...) — withholding on
	// errs>0 unconditionally starves every dependent of an export that would
	// have decoded fine, which is worse than the leniency this whole
	// function already extends to Incomplete (see its own doc). Only a blob
	// that genuinely fails writeAndValidateExport's own round-trip check —
	// tpkg reaching gcexportdata.Write with an object taint that check
	// errors alone do not reliably predict, see its doc — is withheld: a
	// dependent asking for THIS pkgPath's export data then gets
	// casExportSource's own clean miss (see its ExportData doc — an empty
	// blob is never reported as a hit), so Importer.resolve falls through to
	// its fallback tier (internal/depexport.Cache, declaration-only
	// source-checking pkgPath itself — see depcheck.GraphMetadataSource's
	// doc for why this works for a root package too) instead of decoding
	// corrupt bytes or failing outright on an empty ones.
	exportBlob, roundTripErr := writeUnitExport(tpkg, fset)
	if roundTripErr != nil {
		exportBlob = nil
		incomplete = true
		firstError = roundTripErr.Error()
	}
	// The check whose errors are reported is the one of factsFiles, and of
	// reportedSubject if that holds one.
	reported, unresolved := errs, check.UnresolvedImport(errs)
	reportedSubject := set.subject
	if len(testFiles) > 0 {
		testASTs, testFileList, testParseErrs := parseSources(fset, testFiles, readFile, texts)
		parseErrs = append(parseErrs, testParseErrs...)
		factsFiles = append(append([]*ast.File(nil), files...), testASTs...)
		factsFileList = append(append([]string(nil), fileList...), testFileList...)
		ftpkg, finfo, testErrs := typecheck.CheckPackage(fset, factsFiles, pkgPath, imp, options...)
		if ftpkg == nil {
			return checkResult{}, fmt.Errorf("index: type-check %s (with test files) produced no package", pkgPath)
		}
		factsTpkg, factsInfo = ftpkg, finfo
		// The pass with the test files sees all the package declares.
		reportedSubject = nil
		reported, unresolved = testErrs, unresolved || check.UnresolvedImport(testErrs)
		if firstError == "" && len(testErrs) > 0 {
			firstError = testErrs[0].Error()
		}
		incomplete = incomplete || len(testErrs) > 0
	}

	pkgHash := store.Hash(pkgPath)
	b := store.NewBuilder()
	enc := &typecheck.PathEncoder{Declaring: set.declaring, Import: func(path string) (*types.Package, error) {
		if path == pkgPath {
			return factsTpkg, nil
		}
		return imp.Import(path)
	}}
	idx := extractFacts(fset, pkgHash, factsTpkg, factsInfo, factsFiles, factsFileList, b, root, relative, enc)
	factsBlob, err := b.Build()
	if err != nil {
		return checkResult{}, fmt.Errorf("index: build facts blob for %s: %w", pkgPath, err)
	}

	src := check.Source{Fset: fset, Files: factsFiles, Pkg: factsTpkg, Info: factsInfo, ParseErrs: parseErrs, TypeErrs: reported, Texts: texts}
	report := newReport(pkgPath, &src, root, relative)
	report.Unresolved = unresolved
	told := func(problems map[string]check.ImportProblem) Report {
		ruled := src
		ruled.Problems = problems
		_, _, ruled.TypeErrs = checkFiles(fset, factsFiles, pkgPath, check.Guard(imp, problems), reportedSubject, options...)
		r := newReport(pkgPath, &ruled, root, relative)
		// Whether the dependencies can be trusted is for the check that
		// resolves them all to say.
		r.Unresolved = unresolved
		return r
	}
	return checkResult{Facts: factsBlob, Export: exportBlob, APIHash: positionFreeHash(tpkg, exportBlob), Index: idx, Incomplete: incomplete, FirstError: firstError, report: report, files: factsFiles, told: told}, nil
}

// checkFiles type-checks files as pkgPath, as the external test package of
// subject if that is not nil.
func checkFiles(fset *token.FileSet, files []*ast.File, pkgPath string, imp types.ImporterFrom, subject func() (typecheck.Subject, bool), options ...typecheck.Option) (*types.Package, *types.Info, []types.Error) {
	if subject != nil {
		return typecheck.CheckExternalTest(fset, files, pkgPath, imp, subject, options...)
	}
	return typecheck.CheckPackage(fset, files, pkgPath, imp, options...)
}

// writeUnitExport is writeAndValidateExport, replaced by tests, which so must
// not run in parallel, to withhold a package's export data.
var writeUnitExport = writeAndValidateExport

// writeAndValidateExport first refuses tpkg outright if
// typecheck.DuplicateImportPath finds it — the confirmed cause of every
// production round-trip-decode failure so far (see its own doc for the
// x/tools decode-site) — then encodes tpkg's exported API and immediately
// decodes it back (into a throwaway fset/cache, never one a real caller
// shares — mirroring internal/depexport.Cache.checkAndPersist's identical
// self-check) before trusting the result, so a write that silently produced
// bytes gcexportdata.Read cannot reliably decode is caught here instead of
// persisted to cas and served to every dependent that imports pkgPath.
//
// The round-trip check remains the backstop for every OTHER corruption
// shape, including this one distinct from (but related to)
// the identity-split family typecheck.Cache's own doc describes:
// go/types.Config.Check's error recovery can leave a declaration reachable
// from tpkg's own exported API — most concretely, a generic instantiation's
// synthesized method, e.g. when a call site's own generic-interface-
// satisfaction check fails — with an invalid or missing *types.Signature.
// gcexportdata's writer (internal/gcimporter's non-shallow doDecl) has no
// guard for that: confirmed reproducible, it can panic
// (go/types.(*Signature).Recv on a nil receiver) or otherwise produce a
// blob that writes without error but panics ("internal error while
// importing ...: invalid memory address or nil pointer dereference",
// gcimporter's own recovered-panic error shape) on a later decode. The
// caller calls this unconditionally, even when tpkg's own check reported
// errors (see checkOnePackage's own doc for why withholding on errs>0
// alone is too strict): a check error does not reliably predict this
// panic, and the vast majority of error-tainted checks still produce a
// perfectly decodable blob, so this round-trip is what actually decides
// whether tpkg's export is safe to use — not whether its check was clean.
//
// WriteExport's own panic is recovered here, not left to
// processUnitRecovered's much coarser recover: that one discards pkgPath's
// entry entirely (facts included), where this call's own caller degrades to
// Incomplete instead — the facts extractFacts produces from tpkg/info never
// go through gcexportdata at all, so they are unaffected by whatever made
// Write panic and remain safe to keep.
func writeAndValidateExport(tpkg *types.Package, fset *token.FileSet) (blob []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			// The stack is logged, not folded into err, the same split
			// processUnitRecovered's own top-level recover uses: firstError
			// (this error's eventual destination — see checkOnePackage's
			// doc) is a one-line diagnostic sample, not a dump target, but
			// WriteExport's panic site is otherwise unrecoverable
			// information once this defer returns.
			log.Printf("index: write export data for %s panicked: %v\n%s", tpkg.Path(), r, debug.Stack())
			err = fmt.Errorf("index: write export data for %s panicked: %v", tpkg.Path(), r)
		}
	}()
	if dup := typecheck.DuplicateImportPath(tpkg); dup != "" {
		return nil, fmt.Errorf("index: export data for %s would reference two non-identical packages both named %q (an identity split somewhere in its dependency resolution — see typecheck.DuplicateImportPath's doc)", tpkg.Path(), dup)
	}
	blob, err = typecheck.WriteExport(tpkg, fset)
	if err != nil {
		return nil, fmt.Errorf("index: write export data for %s: %w", tpkg.Path(), err)
	}
	if _, err := typecheck.ReadExport(blob, token.NewFileSet(), tpkg.Path(), typecheck.NewCache()); err != nil {
		return nil, fmt.Errorf("index: export data for %s does not round-trip decode: %w", tpkg.Path(), err)
	}
	return blob, nil
}

// parseGoFiles parses every file in goFiles (via readFile), skipping any
// that cannot be read or produce no AST at all. It returns the parsed files
// alongside the matching subset of goFiles.
func parseGoFiles(fset *token.FileSet, goFiles []string, readFile func(string) ([]byte, error)) (files []*ast.File, fileList []string) {
	files, fileList, _ = parseSources(fset, goFiles, readFile, make(map[string][]byte, len(goFiles)))
	return files, fileList
}

// parseSources is parseGoFiles, returning the syntax errors too and recording
// in texts what each file held.
func parseSources(fset *token.FileSet, goFiles []string, readFile func(string) ([]byte, error), texts map[string][]byte) (files []*ast.File, fileList []string, errs scanner.ErrorList) {
	files = make([]*ast.File, 0, len(goFiles))
	fileList = make([]string, 0, len(goFiles))
	for _, gf := range goFiles {
		src, err := readFile(gf)
		if err != nil {
			continue
		}
		// The errors are those of the file as it is; what it declares is
		// read as gopls reads it.
		f, err := check.ParseRepaired(fset, gf, src, parseMode)
		texts[gf] = src
		var list scanner.ErrorList
		if errors.As(err, &list) {
			errs = append(errs, list...)
		}
		if f == nil {
			continue
		}
		files = append(files, f)
		fileList = append(fileList, gf)
	}
	return files, fileList, errs
}
