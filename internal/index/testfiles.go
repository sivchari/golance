package index

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/sivchari/golance/internal/graph"
)

// testFilesInPackage returns the in-package _test.go files found in pkg.Dir
// alongside pkg.GoFiles, without which a unit's facts index has nothing to
// say about a definition, reference, or implementation query for a position
// inside one. The directory is listed, rather than pkg.TestGoFiles used, so
// that a test file created since the graph was loaded is indexed too; a file
// build constraints exclude is left out (see graph.Package.Excluded). For a
// directory holding only test files, the package's name comes from the graph. Mirrors internal/check.Engine's
// resolveFiles/canonicalPackageName (in place since v0.1.7 for hover/
// completion/inlay hints in test files): a file only counts as "in package"
// if its own package clause matches pkg's canonical (non-test) package
// name, so the external "_test"-suffixed test package contributes nothing
// here either. That package gets its own, separate facts-index unit instead
// (see isExternalTestOfRoot and processUnit's own handling of pkg.GoFiles),
// mirroring how internal/check.Engine gives it its own variantExternalTest
// unit rather than folding it into the base package's.
//
// pkg itself being that external test package (pkg.ForTest != "") reports
// no test files at all: its own GoFiles, reported directly by the graph
// (see graph.go's fromPackages), is already its complete, correct file set,
// so there is nothing here to add — scanning the directory again by its own
// "_test"-suffixed package clause would just rediscover, and duplicate, the
// very files pkg.GoFiles already lists.
//
// File content is read through reader rather than os.ReadFile directly, so
// a ReindexPackages run driven by an editor overlay (see FileReader's doc) sees a
// file's unsaved content instead of what is on disk — consistent with every
// other read processUnit performs through the same reader. Directory
// listing itself is always disk-based (os.ReadDir): a didSave notification
// — the only trigger for reindexing a single package — is only sent once
// its client has already written the file to disk, so a brand new
// _test.go file is already discoverable there by the time this runs.
//
// Any failure along the way (the directory cannot be listed, or pkg's own
// canonical package name cannot be determined) degrades to no test files at
// all rather than failing the whole unit: cross-reference features for the
// rest of the package are unaffected, only this run's test-file coverage is
// skipped.
func testFilesInPackage(pkg *graph.Package, reader FileReader) []string {
	if pkg.ForTest != "" {
		return nil
	}
	name, ok := canonicalPackageName(pkg.GoFiles, reader)
	if len(pkg.GoFiles) == 0 {
		name, ok = pkg.Name, pkg.Name != ""
	}
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(pkg.Dir)
	if err != nil {
		return nil
	}
	var tests []string
	for _, ent := range entries {
		if ent.IsDir() || !isTestGoFile(ent.Name()) {
			continue
		}
		path := filepath.Join(pkg.Dir, ent.Name())
		if pn, ok := packageClauseName(path, reader); ok && pn == name && !pkg.Excluded(path, reader, false) {
			tests = append(tests, path)
		}
	}
	sort.Strings(tests)
	return tests
}

// isTestGoFile reports whether base (a directory entry's base name) is a
// candidate in-package test file: the Go tool's own "_test.go" convention,
// excluding names it ignores entirely (a leading "." or "_").
func isTestGoFile(base string) bool {
	if !strings.HasSuffix(base, "_test.go") {
		return false
	}
	return !strings.HasPrefix(base, ".") && !strings.HasPrefix(base, "_")
}

// canonicalPackageName determines a package's declared Go package name from
// the first of goFiles (pkg's own known non-test files, which cannot be the
// external "_test" package) whose package clause reader can parse.
func canonicalPackageName(goFiles []string, reader FileReader) (string, bool) {
	for _, f := range goFiles {
		if name, ok := packageClauseName(f, reader); ok {
			return name, true
		}
	}
	return "", false
}

// packageClauseName reads path's package clause only (via reader), without
// parsing the rest of the file.
func packageClauseName(path string, reader FileReader) (string, bool) {
	src, err := reader(path)
	if err != nil {
		return "", false
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.PackageClauseOnly)
	if err != nil || f == nil {
		return "", false
	}
	return f.Name.Name, true
}

// effectiveGoFiles returns goFiles plus testFiles: the full file set
// processUnit indexes for one unit (pkg's own non-test files from the
// graph, plus its in-package _test.go files from testFilesInPackage).
func effectiveGoFiles(goFiles, testFiles []string) []string {
	if len(testFiles) == 0 {
		return goFiles
	}
	out := make([]string, 0, len(goFiles)+len(testFiles))
	out = append(out, goFiles...)
	out = append(out, testFiles...)
	return out
}

// includedGoFiles returns pkg's non-test files without those build
// constraints have come to exclude since the graph was loaded. All of them are
// returned if that would leave none.
func includedGoFiles(pkg *graph.Package, reader FileReader) []string {
	excluded := func(path string) bool { return pkg.Excluded(path, reader, false) }
	if !slices.ContainsFunc(pkg.GoFiles, excluded) {
		return pkg.GoFiles
	}
	included := slices.DeleteFunc(slices.Clone(pkg.GoFiles), excluded)
	if len(included) == 0 {
		return pkg.GoFiles
	}
	return included
}

// isExternalTestOfRoot reports whether pkg is a workspace directory's
// external "_test"-suffixed test package: pkg.ForTest names a Root package
// sharing pkg's own directory. graph.go's fromPackages already gives such a
// package its own real, distinct pkgPath (see graph.Package.ForTest's own
// doc) — internal/index's units are already keyed by pkgPath, so unlike
// internal/check.GraphSource (which synthesizes an on-demand marker
// pkgPath, needed there for editor-overlay-aware, not-yet-graph-known
// files) nothing further needs synthesizing here; scheduler.go's
// schedulableRoot uses this directly to decide which directories get a
// second, independent facts-index unit alongside their base package,
// mirroring check.Engine's own two-variants-per-directory model
// (variantBase/variantExternalTest).
//
// The directory check excludes the rare intermediate-test-variant case
// documented on graph.Package.ForTest: a ForTest-tagged entry whose real
// files live in a completely different directory (e.g. a GOROOT package
// rebuilt specially for a workspace test's own context, never otherwise
// reached) is not this directory's own test package at all, and must not
// be scheduled or resolved as though it were.
func isExternalTestOfRoot(snap *graph.Snapshot, pkg *graph.Package) bool {
	if pkg.ForTest == "" {
		return false
	}
	base, ok := snap.Packages[pkg.ForTest]
	return ok && base.Root && base.Dir == pkg.Dir
}
