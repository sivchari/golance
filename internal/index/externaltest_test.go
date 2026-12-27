package index

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// This file is the permanent regression suite for audit-navigation.md's
// finding 1 (an external "_test"-suffixed test package's files are never
// indexed at all) at the facts-index level: it verifies Build now schedules
// and type-checks such a package as its own unit (schedulableRoot,
// isExternalTestOfRoot), with its own outbound references recorded in the
// reverse posting index, without disturbing the base package's own unit.

// writeExternalTestModule writes a module with one directory ("foo")
// declaring a base package, an in-package _test.go file, and an external
// "_test"-suffixed test package file that imports the base package by its
// real import path — the shape isExternalTestOfRoot recognizes.
func writeExternalTestModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/exttestmod\n\ngo 1.23\n")
	writeFile(t, dir, "foo/foo.go", "package foo\n\n// Symbol returns a constant used by tests.\nfunc Symbol() int { return 42 }\n")
	writeFile(t, dir, "foo/foo_test.go", "package foo\n\nimport \"testing\"\n\nfunc TestInPackage(t *testing.T) {\n\tif Symbol() != 42 {\n\t\tt.Fatal(\"Symbol() != 42\")\n\t}\n}\n")
	writeFile(t, dir, "foo/foo_ext_test.go", "package foo_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/exttestmod/foo\"\n)\n\nfunc TestExternal(t *testing.T) {\n\tif foo.Symbol() != 42 {\n\t\tt.Fatal(\"foo.Symbol() != 42\")\n\t}\n}\n")
	return dir
}

// findExternalTestPkgPath returns the pkgPath of basePkgPath's external
// "_test"-suffixed test package in snap (isExternalTestOfRoot), failing t
// if none is found — used instead of hardcoding go/packages' own PkgPath
// naming convention for it, so this test does not depend on that detail.
func findExternalTestPkgPath(t *testing.T, snap *graph.Snapshot, basePkgPath string) string {
	t.Helper()
	for path, pkg := range snap.Packages {
		if isExternalTestOfRoot(snap, pkg) && pkg.ForTest == basePkgPath {
			return path
		}
	}
	t.Fatalf("no external test package of %s found in snapshot", basePkgPath)
	return ""
}

// unitFiles returns the base names of the files in pkgPath's facts unit.
func unitFiles(t *testing.T, db *store.DB, cas *store.CAS, pkgPath string) []string {
	t.Helper()
	var names []string
	viewFacts(t, db, cas, pkgPath, func(v *store.View) {
		for i := range v.FileCount() {
			f, err := v.FileAt(i)
			if err != nil {
				t.Fatalf("FileAt(%d): %v", i, err)
			}
			names = append(names, filepath.Base(f))
		}
	})
	slices.Sort(names)
	return names
}

// TestBuild_ExternalTestPackageGetsOwnUnit verifies that Build type-checks
// a directory's external "_test" package as its own facts-index unit,
// distinct from the base package's, and records its outbound reference to
// the base package's exported symbol in the reverse posting index — the
// property textDocument/references and rename both depend on (see
// internal/xref.Resolver.locationsForAll/postingsFor).
func TestBuild_ExternalTestPackageGetsOwnUnit(t *testing.T) {
	dir := writeExternalTestModule(t)
	snap, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	const pkgFoo = "example.com/exttestmod/foo"
	pkgFooTest := findExternalTestPkgPath(t, snap, pkgFoo)

	db := openTestDB(t)
	cas := openTestCAS(t)

	stats, err := Build(context.Background(), snap, db, cas, &Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("Build: %d errors", stats.Errors)
	}
	if stats.Processed != 2 {
		t.Errorf("Processed = %d, want 2 (foo, foo_test)", stats.Processed)
	}

	for pkgPath, want := range map[string][]string{
		pkgFooTest: {"foo_ext_test.go"},
		pkgFoo:     {"foo.go", "foo_test.go"},
	} {
		if got := unitFiles(t, db, cas, pkgPath); !slices.Equal(got, want) {
			t.Errorf("files of %s = %v, want %v", pkgPath, got, want)
		}
	}

	// References and rename find the use in the external test file through
	// this posting.
	recs, err := db.PostingsFor(context.Background(), store.Hash(pkgFoo), findSymbolByName(t, db, cas, pkgFoo, "Symbol"))
	if err != nil {
		t.Fatalf("PostingsFor: %v", err)
	}
	i := slices.IndexFunc(recs, func(r store.PostingRecord) bool { return r.SrcPkgHash == store.Hash(pkgFooTest) })
	if i < 0 || len(recs[i].Locations) != 1 {
		t.Errorf("postings of foo.Symbol = %+v, want one location from %s", recs, pkgFooTest)
	}
}

// TestBuild_ExternalTestPackage_ReindexPropagatesFromBase verifies that
// ReindexPackages, driven off the base package's own path (as a didSave on foo.go
// would be), reprocesses the external test package too (via
// graph.Snapshot.ClosureUnits' reverse-dependency closure, which already
// includes it unconditionally — see graph.go's newSnapshot), keeping its
// facts current without a separate save on the external test file itself.
func TestBuild_ExternalTestPackage_ReindexPropagatesFromBase(t *testing.T) {
	dir := writeExternalTestModule(t)
	snap, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	const pkgFoo = "example.com/exttestmod/foo"
	pkgFooTest := findExternalTestPkgPath(t, snap, pkgFoo)

	db := openTestDB(t)
	cas := openTestCAS(t)
	if _, err := Build(context.Background(), snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Add a new exported symbol to foo.go -- an export-data-changing edit,
	// unlike a body-only change (which ReindexPackages's own early-cutoff behavior
	// deliberately does NOT propagate downstream, since it cannot change
	// what any importer, including the external test package, observes) --
	// and reindex from the base package, exactly as a didSave on foo.go
	// would.
	fooGo := filepath.Join(dir, "foo", "foo.go")
	fooSrc := "package foo\n\n// Symbol returns a constant used by tests.\nfunc Symbol() int { return 42 }\n\n// Extra is a new exported symbol, changing foo's export data.\nfunc Extra() int { return 1 }\n"
	if err := os.WriteFile(fooGo, []byte(fooSrc), 0o600); err != nil {
		t.Fatalf("rewrite foo.go: %v", err)
	}
	stats, err := ReindexPackages(context.Background(), snap, db, cas, []string{pkgFoo}, readFileDisk, &Options{})
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("Reindex: %d errors", stats.Errors)
	}
	if !slices.Contains(stats.Changed, pkgFooTest) {
		t.Errorf("Reindex(%s).Changed = %v, want it to include the external test package %s", pkgFoo, stats.Changed, pkgFooTest)
	}
}
