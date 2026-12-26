package check

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sivchari/golance/internal/typecheck"
)

// runRecheck re-type-checks key's unit: it lists and filters the
// directory's Go files down to the ones declaring key's variant (base or
// external test — see resolveFiles), parses them, resolves dependencies via
// e.newImporter, and type-checks the result. A file declaring the external
// test package imports its base package (if at all) by its ordinary,
// real import path — resolved through the exact same e.newImporter(ctx)
// chain as any other cross-package import, same as every dependency;
// nothing here treats it specially. On success the
// CheckedPackage is committed (see Engine.commit) — cached and, if
// configured, published via Options.OnResult, unless a newer-generation
// recheck for key has already committed. ctx.Err() is checked before and
// after both parsing and type-checking so a canceled recheck returns
// promptly without touching the cache.
func (e *Engine) runRecheck(ctx context.Context, key unitKey) (*CheckedPackage, error) {
	pi, err := e.unitInfo(key)
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	gen := e.nextGen(key)
	e.mu.Lock()
	depSeq := e.jobStateLocked(key).depSeq
	e.mu.Unlock()

	src, err := e.readUnit(pi, key.dir)
	if err != nil {
		return nil, err
	}
	cp := e.reuse(key, src.hash, gen, depSeq)
	if cp == nil {
		if cp, err = e.checkSource(ctx, key, pi, src, true); err != nil {
			return nil, err
		}
		cp.gen, cp.depSeq = gen, depSeq
		e.unitChecks.Add(1)
	}
	e.commit(key, gen, cp)

	return cp, nil
}

// CheckDetached type-checks the unit of dir's package, or of its external test
// package, from what the reader holds now, without caching or publishing the
// result: for a package nothing is open in.
func (e *Engine) CheckDetached(ctx context.Context, dir string, externalTest bool) (*CheckedPackage, error) {
	if e.retired.Load() {
		return nil, context.Canceled
	}
	key := unitKey{dir: dir, variant: variantBase}
	if externalTest {
		key.variant = variantExternalTest
	}
	// Looked up anew: the snapshot may list other files by now. Recording
	// the unit would have InvalidateDependency check and publish it.
	pi, err := e.lookupPackage(key)
	if err != nil {
		return nil, err
	}
	return e.checkWhole(ctx, key, pi, false)
}

// checkWhole builds key's unit. keepParsed retains the parsed files for the
// unit's next check.
func (e *Engine) checkWhole(ctx context.Context, key unitKey, pi pkgInfo, keepParsed bool) (*CheckedPackage, error) {
	src, err := e.readUnit(pi, key.dir)
	if err != nil {
		return nil, err
	}
	return e.checkSource(ctx, key, pi, src, keepParsed)
}

// checkSource is checkWhole of the files src holds.
func (e *Engine) checkSource(ctx context.Context, key unitKey, pi pkgInfo, src *unitSource, keepParsed bool) (*CheckedPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cp := e.unitPackage(key, src, keepParsed)
	cp.pkgPath = pi.pkgPath
	if base, file, ok := excludedVariant(pi.pkgPath); ok {
		cp.pkgPath, cp.excludedFile = e.excludedImportPath(base, file), file
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var problems map[string]ImportProblem
	switch {
	case cp.excludedFile != "": // the unit reports syntax errors only
	case keepParsed:
		problems = e.importProblems(key.dir, cp.pkgPath, cp.files)
	// A detached check reports what the index would, which looks up no
	// imports, and has no one to tell what a lookup finds.
	default:
		problems = e.importRules(cp.pkgPath, cp.files)
	}
	imp := e.newImporter(ctx)
	if p, ok := imp.(prefetcher); ok {
		p.Prefetch(ctx, usableImports(importPaths(cp.files), problems))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	e.typeCheck(ctx, key, cp, cp.files, imp, problems, src.goVersion)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cp, nil
}

// unitPackage returns key's unit as src holds it, parsed and not yet
// type-checked. The files whose package clause does not parse are in no
// package: only their syntax errors are reported.
func (e *Engine) unitPackage(key unitKey, src *unitSource, keepParsed bool) *CheckedPackage {
	fset, files, texts, parseErrs := e.parseUnit(key, src.files, keepParsed)
	clauseless := make([]string, 0, len(src.clauseless))
	for _, f := range src.clauseless {
		clauseless = append(clauseless, f.path)
		texts[f.path] = f.data
		parseErrs = append(parseErrs, parseAt(1, f.path, f.data).errs...)
	}
	parseErrs.Sort()
	return &CheckedPackage{
		dir:         key.dir,
		fset:        fset,
		files:       files,
		clauseless:  clauseless,
		parseErrs:   parseErrs,
		texts:       texts,
		contentHash: src.hash,
	}
}

// importProblems returns what ImportHooks.Check says about the imports of
// files, the syntax of the package pkgPath in dir.
func (e *Engine) importProblems(dir, pkgPath string, files []*ast.File) map[string]ImportProblem {
	if e.imports.Check == nil {
		return nil
	}
	return e.imports.Check(dir, pkgPath, importPaths(files))
}

// importRules returns what ImportHooks.Rules says about the imports of files,
// the syntax of the package pkgPath.
func (e *Engine) importRules(pkgPath string, files []*ast.File) map[string]ImportProblem {
	if e.imports.Rules == nil {
		return nil
	}
	return e.imports.Rules(pkgPath, importPaths(files))
}

// typeCheck type-checks files, the syntax of cp's unit with or without all of
// its function bodies, and gives cp what that finds. Imports are resolved
// through imp, but for those with one of problems.
func (e *Engine) typeCheck(ctx context.Context, key unitKey, cp *CheckedPackage, files []*ast.File, imp types.ImporterFrom, problems map[string]ImportProblem, goVersion string) {
	pkg, info, typeErrs := e.checkUnit(key, cp.fset, files, cp.pkgPath, cancelable(ctx, guard(imp, problems, e.imports.Failed)),
		typecheck.WithGoVersion(goVersion), typecheck.WithArch(e.opts.Arch))
	cp.pkg, cp.info = pkg, info
	if pkg != nil {
		// Resolved by the requests that need it, after the check's context has
		// ended: nothing here may hold up the diagnostics.
		cp.declared = typecheck.NewDeclarations(pkg, info, e.opts.Declaring,
			func() types.ImporterFrom { return e.newImporter(context.Background()) })
	}
	cp.typeErrs, cp.notes, cp.pending = applyImportProblems(files, typeErrs, problems)
	cp.partial = e.partial(imp, problems)
	cp.builtAt = time.Now()
}

// partial reports whether a check through imp, told of problems, was missing
// dependencies that are still to come.
func (e *Engine) partial(imp types.ImporterFrom, problems map[string]ImportProblem) bool {
	if p, ok := imp.(partialImporter); ok && p.Partial() {
		return true
	}
	// An import answered for the importer never reaches it, so it cannot have
	// said that the dependencies are not all there yet.
	return e.opts.PartialExpired != nil && !e.opts.PartialExpired() && anyUnresolved(problems)
}

// partialImporter is implemented by an importer that can leave an import
// unresolved for now, and says whether it did.
type partialImporter interface {
	Partial() bool
}

// unitInfo returns the package key's unit holds.
func (e *Engine) unitInfo(key unitKey) (pkgInfo, error) {
	e.mu.Lock()
	pi, ok := e.dirs[key]
	e.mu.Unlock()
	if ok {
		return pi, nil
	}
	return e.resolvePackage(key)
}

// prefetcher is implemented by an importer that can prepare several imports
// at once, in parallel, before type-checking asks for them one at a time.
type prefetcher interface {
	Prefetch(ctx context.Context, paths []string)
}

// importPaths returns the distinct paths files import, excluding the
// pseudo-packages "C" and "unsafe".
func importPaths(files []*ast.File) []string {
	seen := map[string]bool{"C": true, "unsafe": true}
	var paths []string
	for _, f := range files {
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil || seen[path] {
				continue
			}
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

// resolvePackage determines key's package by probing SnapshotSource with
// each candidate Go file in key.dir until one resolves to key itself (its
// directory and variant both match — a directory can have a candidate file
// for each of its (at most two) units, so a probe matching only the
// directory is not enough once key.variant is checked, see unitKeyFor).
// Used when a unit is invalidated before any file in it has been resolved
// via Get or SetFocus.
func (e *Engine) resolvePackage(key unitKey) (pkgInfo, error) {
	pi, err := e.lookupPackage(key)
	if err != nil {
		return pkgInfo{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dirs[key] = pi
	return pi, nil
}

// lookupPackage is resolvePackage without making the unit one Engine knows.
func (e *Engine) lookupPackage(key unitKey) (pkgInfo, error) {
	candidates, err := e.listCandidateFiles(key.dir)
	if err != nil {
		return pkgInfo{}, err
	}
	for _, path := range candidates {
		pkgPath, d, goFiles, ok := e.snap.PackageForFile(path)
		if !ok || d != key.dir || unitKeyFor(pkgPath, d) != key {
			continue
		}
		return pkgInfo{pkgPath: pkgPath, goFiles: goFiles}, nil
	}
	return pkgInfo{}, fmt.Errorf("check: no known package for directory %s", key.dir)
}

// resolveFiles lists dir's candidate Go files and filters them down to
// those declaring pi's package: for the base variant, the non-test files
// SnapshotSource already knows about, plus any _test.go file in the same
// package (the external "_test"-suffixed test package is excluded — see
// canonicalPackageName); files build constraints exclude are left out. For an
// excluded file's own unit see excludedUnitFiles; for the external test
// variant (recognized from
// pi.pkgPath, see externalTestVariant), the reverse — only the "_test"
// -suffixed package's own files.
//
// The base variant also gets, as clauseless, the files whose package clause
// does not parse. A directory with no other has a base unit all the same.
func (e *Engine) resolveFiles(pi pkgInfo, dir string, r *unitReader) (files, clauseless []string, err error) {
	candidates, err := e.listCandidateFiles(dir)
	if err != nil {
		return nil, nil, err
	}
	if _, file, ok := excludedVariant(pi.pkgPath); ok {
		return e.excludedUnitFiles(file, candidates), nil, nil
	}
	built := candidates[:0]
	for _, path := range candidates {
		if !r.excluded(path) {
			built = append(built, path)
		}
	}
	candidates = built

	if _, external := externalTestVariant(pi.pkgPath); !external {
		for _, path := range candidates {
			if _, ok := r.clauseName(path); ok {
				continue
			}
			// Gone since it was listed is not the same.
			if _, err := r.read(path); err == nil {
				clauseless = append(clauseless, path)
			}
		}
	}

	name, err := canonicalPackageName(pi, candidates, r.clauseName)
	if err != nil {
		if len(clauseless) > 0 {
			return nil, clauseless, nil
		}
		return nil, nil, err
	}

	files = make([]string, 0, len(candidates))
	for _, path := range candidates {
		if pn, ok := r.clauseName(path); ok && pn == name {
			files = append(files, path)
		}
	}
	return files, clauseless, nil
}

// canonicalPackageName determines the Go package name resolveFiles should
// keep among dir's candidates. For the external test variant it is the
// first "_test"-suffixed package clause found (pi.goFiles is always empty
// for this variant — see GraphSource.PackageForFile — so there is nothing
// to prefer there). For the base variant (the pre-existing behavior,
// unchanged) it is pi's known non-test files' name, preferred over falling
// back to the first non-"_test" package clause found among candidates.
func canonicalPackageName(pi pkgInfo, candidates []string, clauseName func(string) (string, bool)) (string, error) {
	if _, ok := externalTestVariant(pi.pkgPath); ok {
		for _, f := range candidates {
			if name, ok := clauseName(f); ok && strings.HasSuffix(name, "_test") {
				return name, nil
			}
		}
		return "", fmt.Errorf("check: no external test package clause found among %v", candidates)
	}
	for _, f := range pi.goFiles {
		if name, ok := clauseName(f); ok && !strings.HasSuffix(name, "_test") {
			return name, nil
		}
	}
	for _, f := range candidates {
		if name, ok := clauseName(f); ok && !strings.HasSuffix(name, "_test") {
			return name, nil
		}
	}
	return "", fmt.Errorf("check: no package clause found among %v", candidates)
}

// fileCacheEntry is one readFile memoization: path's content as of modTime
// and size, both read straight from the same os.Stat call that validates
// it.
type fileCacheEntry struct {
	modTime  time.Time
	size     int64
	data     []byte
	lastUsed time.Time
}

// openChecker is an optional capability of an Engine's reader: if it can
// report whether a single path is currently open in the editor (as
// *overlay.Overlay does), readFile never memoizes it — an open document's
// content can change (DidChange) without its on-disk mtime moving, so
// caching it by disk stat would risk serving stale content after an unsaved
// edit. A reader without this capability is never memoized at all, which is
// always correct, just slower.
type openChecker interface {
	IsOpen(path string) bool
}

// readFile returns path's content through e.reader (overlay-aware), the
// same as calling e.reader.ReadFile directly, except a path the reader
// reports as not open (see openChecker) is memoized by disk (mtime, size)
// in e.fc. Both resolveFiles' package-clause filter (packageClauseName) and
// readUnit read every candidate file of a package on every single Get —
// including a Get that ends up being an unchanged-content cache hit, since
// readUnit's hash is what Get compares against the cache to know that.
// Without this, a package of N files pays N full reads-and-parses plus N
// full reads-and-hashes on every request that touches it, even when
// nothing has changed since the last one; with it, an unchanged disk file
// costs one os.Stat both times it is asked for; readFile is measurably the
// dominant cost of a warm, repeated hover otherwise (see
// TestEngine_Get_RepeatedGetOnUnchangedPackageAvoidsDiskRereads).
func (e *Engine) readFile(path string) ([]byte, error) {
	f := e.lookFile(path)
	return f.data, f.err
}

// readStatted returns the content of path, which info describes and which is
// not open, from e.fc if it has not changed since it was read.
func (e *Engine) readStatted(path string, info os.FileInfo) ([]byte, error) {
	now := time.Now()
	e.fcMu.Lock()
	if entry, ok := e.fc[path]; ok && entry.modTime.Equal(info.ModTime()) && entry.size == info.Size() {
		entry.lastUsed = now
		e.fc[path] = entry
		data := entry.data
		e.fcMu.Unlock()
		return data, nil
	}
	e.fcMu.Unlock()

	data, err := e.reader.ReadFile(path)
	if err != nil {
		return nil, err
	}

	e.fcMu.Lock()
	if _, exists := e.fc[path]; !exists && len(e.fc) >= maxFileCache {
		e.evictFileCacheLocked()
	}
	e.fc[path] = fileCacheEntry{modTime: info.ModTime(), size: info.Size(), data: data, lastUsed: now}
	e.fcMu.Unlock()
	return data, nil
}

// evictFileCacheLocked removes the least recently used entry from e.fc, if
// any. Callers must hold e.fcMu.
func (e *Engine) evictFileCacheLocked() {
	var oldestPath string
	var oldestTime time.Time
	found := false
	for path, entry := range e.fc {
		if !found || entry.lastUsed.Before(oldestTime) {
			oldestPath, oldestTime = path, entry.lastUsed
			found = true
		}
	}
	if found {
		delete(e.fc, oldestPath)
	}
}

// dirLister is an optional capability of an Engine's reader: if it can
// report which of its open documents live in a given directory (as
// *overlay.Overlay does), listCandidateFiles includes those alongside
// whatever os.ReadDir finds on disk — so an unsaved new file, which exists
// only in the overlay, is still a candidate for its directory's package.
type dirLister interface {
	OpenFilesInDir(dir string) []string
}

// listCandidateFiles lists dir's regular *.go files, skipping names the Go
// tool itself ignores (leading "." or "_"), unioning disk content with any
// open overlay documents in dir the reader can report (see dirLister). A
// directory that does not exist has none on disk: an editor may hold a new
// file of a directory it has yet to create.
func (e *Engine) listCandidateFiles(dir string) ([]string, error) {
	files, err := e.diskGoFiles(dir)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(files))
	for _, path := range files {
		seen[path] = true
	}
	if lister, ok := e.reader.(dirLister); ok {
		for _, path := range lister.OpenFilesInDir(dir) {
			if seen[path] || !isCandidateGoFile(filepath.Base(path)) {
				continue
			}
			seen[path] = true
			files = append(files, path)
		}
	}
	sort.Strings(files)
	return files, nil
}

// listingSettled is how old a directory's modification time must be for a
// listing to be trusted while the time stays the same: a file added within
// the file system's timestamp granularity of an earlier change does not move
// it. FAT and some network file systems count in steps of two seconds.
const listingSettled = 2 * time.Second

// maxListings bounds Engine.listings.
const maxListings = 1024

// dirListing is the Go files of a directory as of its modification time.
type dirListing struct {
	modTime time.Time
	files   []string
}

// diskGoFiles returns the Go files on disk in dir, sorted, as a slice the
// caller may change.
//
// Every request lists its package's directory, so a listing is kept and the
// directory read again only once its modification time moved.
func (e *Engine) diskGoFiles(dir string) ([]string, error) {
	// Taken before reading: a change during the read moves the time past it.
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		// A directory not made yet holds only what the editor does.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check: read dir %s: %w", dir, err)
	}
	modTime := info.ModTime()
	e.fcMu.Lock()
	listing, ok := e.listings[dir]
	e.fcMu.Unlock()
	if ok && listing.modTime.Equal(modTime) {
		return slices.Clone(listing.files), nil
	}

	settled := time.Since(modTime) > listingSettled
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("check: read dir %s: %w", dir, err)
	}
	var files []string
	for _, ent := range entries {
		if ent.IsDir() || !isCandidateGoFile(ent.Name()) {
			continue
		}
		files = append(files, filepath.Join(dir, ent.Name()))
	}
	if settled {
		e.fcMu.Lock()
		if len(e.listings) >= maxListings {
			clear(e.listings)
		}
		e.listings[dir] = dirListing{modTime: modTime, files: slices.Clone(files)}
		e.fcMu.Unlock()
	}
	return files, nil
}

func isCandidateGoFile(name string) bool {
	if !strings.HasSuffix(name, ".go") {
		return false
	}
	return !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
}
