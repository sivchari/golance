package graph

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/tools/go/packages"
)

const (
	modA = "example.com/simple/a"
	modB = "example.com/simple/b"
	modC = "example.com/simple/c"
)

// TestLoadMode_NeverRequestsExportFile is a regression test for the
// removed `go list -export` path (see internal/depexport's package doc):
// graph.Load is the ONLY go/packages.Load call site left anywhere in
// golance (every other package resolves dependency export data via
// internal/depexport's declaration-only source-checking instead), so
// asserting loadMode itself never sets packages.NeedExportFile is a
// complete, load-bearing guarantee that golance never again asks the Go
// toolchain to compile a package's export data — not merely a check of
// this one call site among several.
func TestLoadMode_NeverRequestsExportFile(t *testing.T) {
	if loadMode&packages.NeedExportFile != 0 {
		t.Error("loadMode requests packages.NeedExportFile; this forces `go list -export`, compiling every matched package with the Go toolchain — see internal/depexport's package doc for why that must never happen again")
	}
}

// withTestCacheDir points cacheBaseDir at a fresh t.TempDir() for the
// duration of t, restoring the previous value once t completes. This is the
// seam every test touching CacheFile/SaveCache/LoadCacheFor/Stale must go
// through: cacheBaseDir's production default (os.UserCacheDir()) ignores
// XDG_CACHE_HOME on darwin, so setting that environment variable alone does
// not isolate these calls from the developer's real
// ~/Library/Caches/golance directory on that platform.
func withTestCacheDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	prev := cacheBaseDir
	cacheBaseDir = func() string { return dir }
	t.Cleanup(func() { cacheBaseDir = prev })
}

func loadTestdata(t *testing.T) *Snapshot {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "simple"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := Load(Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return snap
}

func TestLoad_TopoOrder(t *testing.T) {
	snap := loadTestdata(t)

	for _, path := range []string{modA, modB, modC} {
		if _, ok := snap.Package(path); !ok {
			t.Errorf("Packages missing %s", path)
		}
	}

	idx := make(map[string]int, len(snap.Order))
	for i, path := range snap.Order {
		idx[path] = i
	}
	if idx[modA] >= idx[modB] {
		t.Errorf("topo order: want a before b, got order %v", snap.Order)
	}
	if idx[modB] >= idx[modC] {
		t.Errorf("topo order: want b before c, got order %v", snap.Order)
	}
}

// TestLoad_PackageName checks that Package.Name is populated straight from
// go/packages' NeedName result (see loadMode) — the candidate source
// internal/server's unimported-completion index relies on to avoid ever
// having to open and parse a package's files itself just to learn its
// declared name.
func TestLoad_PackageName(t *testing.T) {
	snap := loadTestdata(t)

	for path, want := range map[string]string{modA: "a", modB: "b", modC: "c"} {
		pkg, ok := snap.Package(path)
		if !ok {
			t.Fatalf("Package(%s) missing", path)
		}
		if pkg.Name != want {
			t.Errorf("Package(%s).Name = %q, want %q", path, pkg.Name, want)
		}
	}
}

// TestLoad_TestOnlyImports checks the core Phase 1 fix: loading with
// Config.Tests: true (see Load's doc) makes "testing" — imported only by
// a's in-package _test.go file, never by any production file in this
// module — a real graph node with usable Dir/Name/GoFiles, and records it
// on modA's TestImports, not Imports (see Package.TestImports's doc).
func TestLoad_TestOnlyImports(t *testing.T) {
	snap := loadTestdata(t)

	testingPkg, ok := snap.Package("testing")
	if !ok {
		t.Fatal(`Package("testing") missing: test-only imports were not loaded`)
	}
	if testingPkg.Name != "testing" {
		t.Errorf(`Package("testing").Name = %q, want "testing"`, testingPkg.Name)
	}
	if testingPkg.Dir == "" || len(testingPkg.GoFiles) == 0 {
		t.Errorf(`Package("testing") has Dir=%q GoFiles=%v, want both populated`, testingPkg.Dir, testingPkg.GoFiles)
	}
	if testingPkg.Root {
		t.Error(`Package("testing").Root = true, want false: it never matched a Load pattern directly`)
	}

	a, ok := snap.Package(modA)
	if !ok {
		t.Fatalf("Package(%s) missing", modA)
	}
	if slices.Contains(a.Imports, "testing") {
		t.Errorf("Package(%s).Imports contains %q, want it only in TestImports", modA, "testing")
	}
	if !slices.Contains(a.TestImports, "testing") {
		t.Errorf("Package(%s).TestImports = %v, want it to contain %q", modA, a.TestImports, "testing")
	}
}

// TestLoad_TestMainDependencies checks that a package only the generated test
// main imports is not part of the graph, as it is not of gopls's: no source
// can import it, and its types would answer implementation queries.
func TestLoad_TestMainDependencies(t *testing.T) {
	snap := loadTestdata(t)

	for _, path := range []string{"testing/internal/testdeps", "internal/fuzz"} {
		if _, ok := snap.Package(path); ok {
			t.Errorf("Package(%q) is in the graph, want only the test main to import it", path)
		}
	}
}

// TestLoad_TestMainImports checks that what a test main imports and source
// can import too is part of the graph although no file imports it, so that a
// file build constraints exclude can be checked against it.
func TestLoad_TestMainImports(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":      "module example.com/m\n\ngo 1.26\n",
		"m.go":        "package m\n",
		"own_test.go": "package m\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := Load(Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := snap.Package("testing"); !ok {
		t.Error(`Package("testing") is not in the graph`)
	}
	if _, ok := snap.Package("testing/internal/testdeps"); ok {
		t.Error(`Package("testing/internal/testdeps") is in the graph`)
	}
}

// TestLoad_ExternalTestPackage checks that b's external "_test" test
// package ("example.com/simple/b_test", declared in b/b_test.go) gets its
// own canonical, non-Root graph node distinct from b's, with its own real
// Imports — including c, which (in production) imports b itself. That
// "test imports something that imports the package under test" shape is
// only legal for an EXTERNAL test package (a distinct PkgPath from b's own;
// an in-package test attempting it is a real import cycle go list itself
// rejects) — see fromPackages's external-variant branch and its doc for why
// b_test staying its own node, never merged into b, is what keeps this
// import-cycle-safe: nothing imports b_test in turn, so it can never
// participate in a topoOrder cycle regardless of what it itself imports.
func TestLoad_ExternalTestPackage(t *testing.T) {
	snap := loadTestdata(t)

	const extPath = modB + "_test"
	ext, ok := snap.Package(extPath)
	if !ok {
		t.Fatalf("Package(%s) missing: external test package was not loaded", extPath)
	}
	if ext.Root {
		t.Errorf("Package(%s).Root = true, want false", extPath)
	}
	for _, want := range []string{modB, modC, "testing"} {
		if !slices.Contains(ext.Imports, want) {
			t.Errorf("Package(%s).Imports = %v, want it to contain %q", extPath, ext.Imports, want)
		}
	}

	// b itself must stay unaffected: its own Imports/TestImports come from
	// b.go alone (no in-package test file), not from the separate b_test
	// package that happens to live in the same directory.
	b, ok := snap.Package(modB)
	if !ok {
		t.Fatalf("Package(%s) missing", modB)
	}
	if len(b.TestImports) != 0 {
		t.Errorf("Package(%s).TestImports = %v, want empty (b has no in-package test file)", modB, b.TestImports)
	}
	if slices.Contains(b.Imports, modC) {
		t.Errorf("Package(%s).Imports = %v, want it unaffected by b_test's own import of c", modB, b.Imports)
	}

	// Order must still place a before b before c: b_test's own edge into c
	// (topologically "after" b) never feeds back into anything topoOrder
	// computes over, since nothing imports b_test.
	idx := make(map[string]int, len(snap.Order))
	for i, path := range snap.Order {
		idx[path] = i
	}
	if idx[modA] >= idx[modB] {
		t.Errorf("topo order: want a before b, got order %v", snap.Order)
	}
	if idx[modB] >= idx[modC] {
		t.Errorf("topo order: want b before c, got order %v", snap.Order)
	}
}

// TestSnapshot_ClosureUnits also covers b_test (b's external test package,
// see TestLoad_ExternalTestPackage) correctly appearing in a's and c's
// closures: b_test genuinely imports c, which imports b, which imports a,
// so it is a real (if non-Root, non-indexed — see index/scheduler.go's
// Root-only fan-in) transitive importer of both.
func TestSnapshot_ClosureUnits(t *testing.T) {
	snap := loadTestdata(t)

	got := snap.ClosureUnits(modA)
	want := []string{modA, modB, modC, modB + "_test"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("ClosureUnits(%s) = %v, want %v", modA, got, want)
	}

	got = snap.ClosureUnits(modC)
	want = []string{modC, modB + "_test"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("ClosureUnits(%s) = %v, want %v", modC, got, want)
	}
}

// TestSnapshot_ClosureUnits_IncludesTestOnlyImporter is H11's regression
// test: testdata/testimportclosure's consumer package has NO production
// import of dep at all — only consumer_test.go (an in-package test file)
// does, recorded on Package.TestImports rather than Imports (see
// TestLoad_TestOnlyImports's identical fixture shape). Before revDeps also
// walked TestImports, ClosureUnits(dep) never reached consumer at all, so a
// reindex driven off dep's export data change never revisited consumer's
// test-only facts, leaving them stale indefinitely.
func TestSnapshot_ClosureUnits_IncludesTestOnlyImporter(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "testimportclosure"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := Load(Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	const depPath = "example.com/closuretest/dep"
	const consumerPath = "example.com/closuretest/consumer"

	consumer, ok := snap.Package(consumerPath)
	if !ok {
		t.Fatalf("Package(%s) missing", consumerPath)
	}
	if slices.Contains(consumer.Imports, depPath) {
		t.Fatalf("fixture invalid: Package(%s).Imports already contains %s; this test needs a TEST-ONLY edge (see Package.TestImports's doc)", consumerPath, depPath)
	}
	if !slices.Contains(consumer.TestImports, depPath) {
		t.Fatalf("fixture invalid: Package(%s).TestImports = %v, want it to contain %s", consumerPath, consumer.TestImports, depPath)
	}

	got := snap.ClosureUnits(depPath)
	if !slices.Contains(got, consumerPath) {
		t.Errorf("ClosureUnits(%s) = %v, want it to include %s (an in-package-test-only importer)", depPath, got, consumerPath)
	}
	n := 0
	for _, p := range got {
		if p == consumerPath {
			n++
		}
	}
	if n != 1 {
		t.Errorf("ClosureUnits(%s) lists %s %d time(s), want exactly 1 (no double-count across Imports/TestImports)", depPath, consumerPath, n)
	}
}

// TestLoad_TestOnlyImportCycleDoesNotFail is H11's cycle-safety regression
// test: testdata/testcycle's q imports p in production, and p's in-package
// test file imports q back — legal in Go (go list's own "p [p.test]"/"p"
// split makes it not a real build cycle) but a genuine cycle in the
// combined Imports+TestImports graph topoOrder now walks (see its own
// doc). Before its cycle-safe fallback, folding TestImports into topoOrder
// at all would have made THIS Load call fail outright with an import-cycle
// error, for a legal Go pattern that has nothing wrong with it.
func TestLoad_TestOnlyImportCycleDoesNotFail(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "testcycle"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := Load(Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	const pPath = "example.com/testcycle/p"
	const qPath = "example.com/testcycle/q"

	pkgP, ok := snap.Package(pPath)
	if !ok {
		t.Fatalf("Package(%s) missing", pPath)
	}
	if !slices.Contains(pkgP.TestImports, qPath) {
		t.Fatalf("fixture invalid: Package(%s).TestImports = %v, want it to contain %s", pPath, pkgP.TestImports, qPath)
	}

	counts := make(map[string]int, len(snap.Order))
	for _, path := range snap.Order {
		counts[path]++
	}
	if counts[pPath] != 1 {
		t.Errorf("Order lists %s %d time(s), want exactly 1", pPath, counts[pPath])
	}
	if counts[qPath] != 1 {
		t.Errorf("Order lists %s %d time(s), want exactly 1", qPath, counts[qPath])
	}
}

func TestCache_RoundTrip(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "simple"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	withTestCacheDir(t)

	snap := loadTestdata(t)
	patterns := []string{"./..."}
	if err := SaveCache(root, patterns, nil, snap); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}

	loaded, ok := LoadCacheFor(Options{Dir: root}, patterns)
	if !ok {
		t.Fatal("LoadCacheFor: ok=false after SaveCache")
	}
	if len(loaded.Packages) != len(snap.Packages) {
		t.Errorf("LoadCacheFor package count = %d, want %d", len(loaded.Packages), len(snap.Packages))
	}
	if !slices.Equal(loaded.Order, snap.Order) {
		t.Errorf("LoadCacheFor order = %v, want %v", loaded.Order, snap.Order)
	}

	if _, ok := LoadCacheFor(Options{Dir: root}, []string{"./other"}); ok {
		t.Error("LoadCacheFor should miss for a different patterns key")
	}

	if Stale(root) {
		t.Error("Stale should be false right after SaveCache with no module file changes")
	}
}

// TestLoadCache_RejectsOldVersion checks that a diskCache written before
// cacheVersion existed (or by an older mismatched version) is treated as a
// miss rather than being served with its packages' Name fields silently
// empty — see cacheVersion's doc for why this matters specifically for
// unimported completion: Stale alone (go.mod/go.sum/go.work mtimes) would
// never catch this, since none of those changed.
func TestLoadCache_RejectsOldVersion(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "simple"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	withTestCacheDir(t)
	patterns := []string{"./..."}

	old := diskCache{Version: cacheVersion - 1, Patterns: patterns, Packages: map[string]*Package{}}
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatalf("marshal old diskCache: %v", err)
	}
	file := CacheFile(root)
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatalf("mkdir cache dir: %v", err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatalf("write old cache file: %v", err)
	}

	if _, ok := LoadCacheFor(Options{Dir: root}, patterns); ok {
		t.Error("LoadCacheFor should miss for a cache written with an old cacheVersion")
	}
}

// TestStale_DeletedTrackedFile verifies that deleting a go.work that
// existed when the cache was saved is itself detected as staleness, not
// just a modification to one that still exists (see Stale's doc).
func TestStale_DeletedTrackedFile(t *testing.T) {
	root := t.TempDir()
	withTestCacheDir(t)

	goWork := filepath.Join(root, "go.work")
	if err := os.WriteFile(goWork, []byte("go 1.23\n"), 0o600); err != nil {
		t.Fatalf("write go.work: %v", err)
	}
	// Back-date go.work so its ModTime is unambiguously older than the
	// cache file SaveCache is about to write, regardless of filesystem
	// mtime resolution.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(goWork, past, past); err != nil {
		t.Fatalf("chtimes go.work: %v", err)
	}

	snap := &Snapshot{Packages: map[string]*Package{}}
	if err := SaveCache(root, []string{"./..."}, nil, snap); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	if Stale(root) {
		t.Fatal("Stale should be false right after SaveCache with go.work present and unchanged")
	}

	if err := os.Remove(goWork); err != nil {
		t.Fatalf("remove go.work: %v", err)
	}
	if !Stale(root) {
		t.Error("Stale should be true after a go.work that existed at cache-save time was deleted")
	}
}
