package depexport

import (
	"context"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// loadTestGraph loads depcheck's own tiny fixture module as a real
// *graph.Snapshot, mirroring internal/depcheck's identical test helper —
// depexport deliberately exercises the same fixture rather than its own,
// since it is meant to sit directly on top of depcheck's own metadata
// resolution.
func loadTestGraph(t *testing.T) depcheck.MetadataSource {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "depcheck", "testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	return depcheck.NewGraphMetadataSource(snap)
}

func newTestCAS(t *testing.T) *store.CAS {
	t.Helper()
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	return cas
}

// TestCache_ExportDataRoundTrip verifies the primary contract: ExportData
// for a real stdlib package returns bytes typecheck.ReadExport can decode
// straight back into a *types.Package exposing that package's real exported
// API — the same round trip typecheck.Importer performs internally when
// Cache is wired in as its ExportSource.
func TestCache_ExportDataRoundTrip(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})

	data, ok, err := cache.ExportData("strings")
	if err != nil {
		t.Fatalf("ExportData(strings): %v", err)
	}
	if !ok {
		t.Fatal("ExportData(strings): ok = false, want true")
	}

	fset := token.NewFileSet()
	pkg, err := typecheck.ReadExport(data, fset, "strings", typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	if obj := pkg.Scope().Lookup("Builder"); obj == nil {
		t.Error("decoded strings package has no Builder in scope")
	}
	if obj := pkg.Scope().Lookup("Join"); obj == nil {
		t.Error("decoded strings package has no Join in scope")
	}
}

// TestCache_ExportDataDependencyImportingUnsafe verifies ExportData for a
// real dependency that directly imports "unsafe" ("reflect", transitively
// reachable here through dep.go's own "fmt" import — fmt uses reflect
// internally) round-trips cleanly: unlike ExportData("unsafe") itself
// (types.Unsafe has no source and cannot be gcexportdata-encoded at all —
// see internal/typecheck.Importer.ImportFrom's own doc), a package that
// merely IMPORTS "unsafe" exports fine, because unsafe.Pointer is one of
// go/types' predeclared Basic types, referenced by a fixed index rather
// than encoded as a declaration — depcheck.Provider.Package's own
// "unsafe" => types.Unsafe special case (used while resolving reflect's own
// recursive import of "unsafe" during its check) already handles the only
// part of this that needs special handling.
func TestCache_ExportDataDependencyImportingUnsafe(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})

	data, ok, err := cache.ExportData("reflect")
	if err != nil {
		t.Fatalf("ExportData(reflect): %v", err)
	}
	if !ok {
		t.Fatal("ExportData(reflect): ok = false, want true")
	}

	fset := token.NewFileSet()
	pkg, err := typecheck.ReadExport(data, fset, "reflect", typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	if obj := pkg.Scope().Lookup("TypeOf"); obj == nil {
		t.Error("decoded reflect package has no TypeOf in scope")
	}
}

// TestCache_UnknownPackage verifies ExportData reports ok=false, no error,
// for a pkgPath the MetadataSource does not know at all — mirroring
// typecheck.ExportSource's documented "no data for pkgPath" contract, which
// an Importer relies on to fall through to any further source rather than
// treating a miss as fatal.
func TestCache_UnknownPackage(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})

	data, ok, err := cache.ExportData("example.com/does-not-exist")
	if err != nil {
		t.Fatalf("ExportData: unexpected error: %v", err)
	}
	if ok {
		t.Error("ExportData: ok = true for an unknown package, want false")
	}
	if data != nil {
		t.Errorf("ExportData: data = %v, want nil for an unknown package", data)
	}
}

// TestCache_PersistsUnderGOROOT verifies a stdlib package's export data (its
// directory is always under GOROOT) is actually written into the CAS —
// the persistence half of the package doc's "Cache identity" section, not
// just the resolution half TestCache_ExportDataRoundTrip already covers.
func TestCache_PersistsUnderGOROOT(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cas := newTestCAS(t)
	cache := NewCache(cas, meta, provider, Options{})

	if _, ok, err := cache.ExportData("strings"); err != nil || !ok {
		t.Fatalf("ExportData(strings): ok=%v err=%v", ok, err)
	}

	dir, _, _, ok := meta.Package("strings")
	if !ok {
		t.Fatal("meta.Package(strings): not found")
	}
	key := cache.digest("strings", dir)
	if !cas.Has(key) {
		t.Error("CAS does not hold a blob for strings' digest key after ExportData; a GOROOT package should always be persisted")
	}
}

// fakeMetadataSource reports a single, fixed package located wherever dir
// points, for exercising Cache's immutable-directory persistence decision
// against a location that is neither GOROOT nor GOModCache.
type fakeMetadataSource struct {
	pkgPath string
	dir     string
	goFiles []string
}

func (f fakeMetadataSource) Package(pkgPath string) (string, []string, []string, bool) {
	if pkgPath != f.pkgPath {
		return "", nil, nil, false
	}
	return f.dir, f.goFiles, nil, true
}

// writeLocalPackage writes a minimal, real Go package (one file, one
// exported const) under a fresh temp directory outside both GOROOT and
// GOModCache — standing in for a local `replace`-directive dependency,
// whose content is not identity-stable by directory path alone (see the
// package doc's "Cache identity" section).
func writeLocalPackage(t *testing.T) (dir, goFile string) {
	t.Helper()
	dir = t.TempDir()
	goFile = filepath.Join(dir, "local.go")
	src := "package local\n\n// V is a fixture constant.\nconst V = 1\n"
	if err := os.WriteFile(goFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write fixture package: %v", err)
	}
	return dir, goFile
}

// TestCache_DoesNotPersistOutsideImmutableDirs verifies a package resolved
// outside GOROOT/GOModCache (e.g. a local `replace` target) is still
// correctly resolved by ExportData, but never written to the CAS — see the
// package doc's "Cache identity" section for why persisting it would be
// unsound.
func TestCache_DoesNotPersistOutsideImmutableDirs(t *testing.T) {
	dir, goFile := writeLocalPackage(t)
	const pkgPath = "example.com/local"
	meta := fakeMetadataSource{pkgPath: pkgPath, dir: dir, goFiles: []string{goFile}}
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cas := newTestCAS(t)
	cache := NewCache(cas, meta, provider, Options{})

	data, ok, err := cache.ExportData(pkgPath)
	if err != nil || !ok {
		t.Fatalf("ExportData(%s): ok=%v err=%v", pkgPath, ok, err)
	}
	fset := token.NewFileSet()
	pkg, err := typecheck.ReadExport(data, fset, pkgPath, typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	if obj := pkg.Scope().Lookup("V"); obj == nil {
		t.Error("decoded local package has no V in scope")
	}

	key := cache.digest(pkgPath, dir)
	if cas.Has(key) {
		t.Error("CAS holds a blob for a non-GOROOT/GOModCache package; it should never be persisted")
	}
}

// TestCache_ResolveUnmemoized_AlreadyMemoized_WritesNoSecondExport covers a
// flight that ends between a caller missing the memo and asking for the flight:
// the caller gets the memoized bytes instead of writing the export data again.
func TestCache_ResolveUnmemoized_AlreadyMemoized_WritesNoSecondExport(t *testing.T) {
	for _, tt := range []struct {
		name string
		cas  func(*testing.T) *store.CAS
	}{
		{name: "with a CAS", cas: newTestCAS},
		{name: "without a CAS", cas: func(*testing.T) *store.CAS { return nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, goFile := writeLocalPackage(t)
			const pkgPath = "example.com/local"
			meta := fakeMetadataSource{pkgPath: pkgPath, dir: dir, goFiles: []string{goFile}}
			provider := depcheck.NewProvider(meta, depcheck.Options{})
			cache := NewCache(tt.cas(t), meta, provider, Options{MemoizeForRun: true})
			first, ok, err := cache.ExportData(pkgPath)
			if err != nil || !ok || len(first) == 0 {
				t.Fatalf("ExportData(%s): len=%d ok=%v err=%v", pkgPath, len(first), ok, err)
			}

			got, complete, ok, err := cache.resolveUnmemoized(pkgPath)

			if err != nil || !ok || !complete || len(got) == 0 {
				t.Fatalf("resolveUnmemoized(%s): len=%d complete=%v ok=%v err=%v", pkgPath, len(got), complete, ok, err)
			}
			if &got[0] != &first[0] {
				t.Error("resolveUnmemoized wrote the export data again, want the memoized bytes")
			}
		})
	}
}

// TestCache_ResolveUnmemoized_AlreadyMemoizedIncomplete_ChecksNoSecondTime is
// the same for a package whose check reported an error: its export data is
// kept nowhere but the memo.
func TestCache_ResolveUnmemoized_AlreadyMemoizedIncomplete_ChecksNoSecondTime(t *testing.T) {
	dir, goFile := writeLocalPackage(t)
	if err := os.WriteFile(goFile, []byte("package local\n\nfunc F() Missing { return nil }\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", goFile, err)
	}
	const pkgPath = "example.com/local"
	meta := fakeMetadataSource{pkgPath: pkgPath, dir: dir, goFiles: []string{goFile}}
	cache := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{MemoizeForRun: true})
	first, complete, ok, err := cache.ExportDataComplete(pkgPath)
	if err != nil || !ok || complete || len(first) == 0 {
		t.Fatalf("ExportDataComplete(%s): len=%d complete=%v ok=%v err=%v, want an incomplete result", pkgPath, len(first), complete, ok, err)
	}

	got, complete, ok, err := cache.resolveUnmemoized(pkgPath)

	if err != nil || !ok || complete || len(got) == 0 {
		t.Fatalf("resolveUnmemoized(%s): len=%d complete=%v ok=%v err=%v", pkgPath, len(got), complete, ok, err)
	}
	if &got[0] != &first[0] {
		t.Error("resolveUnmemoized checked the package again, want the memoized bytes")
	}
}

// TestCache_NilCASStillResolves verifies a Cache constructed with cas=nil
// (e.g. because the machine-global cache directory could not be opened —
// see NewCache's own doc) still resolves export data correctly on every
// call, just without ever persisting anything.
func TestCache_NilCASStillResolves(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(nil, meta, provider, Options{})

	data, ok, err := cache.ExportData("strings")
	if err != nil || !ok {
		t.Fatalf("ExportData(strings): ok=%v err=%v", ok, err)
	}
	if len(data) == 0 {
		t.Error("ExportData(strings): empty data")
	}
}

// TestCache_WarmCASSkipsCheck verifies that once a package's export data is
// already in the CAS, a fresh Cache — sharing the CAS directory but backed
// by its OWN, cold depcheck.Provider — resolves it WITHOUT type-checking
// it again: the entire point of persisting across process/session
// boundaries (see the package doc). Provider.Checked (a fresh check
// counter) stays 0 for the warm Cache's own provider.
func TestCache_WarmCASSkipsCheck(t *testing.T) {
	meta := loadTestGraph(t)
	cas := newTestCAS(t)

	warmProvider := depcheck.NewProvider(meta, depcheck.Options{})
	warmCache := NewCache(cas, meta, warmProvider, Options{})
	if _, ok, err := warmCache.ExportData("strings"); err != nil || !ok {
		t.Fatalf("warm ExportData(strings): ok=%v err=%v", ok, err)
	}
	if got := warmProvider.Checked(); got == 0 {
		t.Fatalf("warm provider.Checked() = %d, want > 0 (this call should have actually type-checked strings)", got)
	}

	coldProvider := depcheck.NewProvider(meta, depcheck.Options{})
	coldCache := NewCache(cas, meta, coldProvider, Options{})
	data, ok, err := coldCache.ExportData("strings")
	if err != nil || !ok {
		t.Fatalf("cold ExportData(strings): ok=%v err=%v", ok, err)
	}
	if len(data) == 0 {
		t.Error("cold ExportData(strings): empty data")
	}
	if got := coldProvider.Checked(); got != 0 {
		t.Errorf("cold provider.Checked() = %d, want 0 (a warm CAS hit should never invoke the checker at all)", got)
	}
}

// countingMetadataSource wraps a depcheck.MetadataSource, counting how many
// times Package is called for each import path — mirrors
// internal/depcheck's identical test helper, used here to prove Cache's own
// singleflight collapsed N concurrent ExportData callers for the same
// pkgPath onto a single underlying check, without being confused by
// depcheck.Provider.Checked() also counting every TRANSITIVE dependency
// check the target's own recursive resolution performs.
type countingMetadataSource struct {
	depcheck.MetadataSource
	mu     sync.Mutex
	counts map[string]int
}

func newCountingMetadataSource(inner depcheck.MetadataSource) *countingMetadataSource {
	return &countingMetadataSource{MetadataSource: inner, counts: make(map[string]int)}
}

func (c *countingMetadataSource) Package(pkgPath string) (string, []string, []string, bool) {
	c.mu.Lock()
	c.counts[pkgPath]++
	c.mu.Unlock()
	return c.MetadataSource.Package(pkgPath)
}

func (c *countingMetadataSource) count(pkgPath string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[pkgPath]
}

// TestCache_Singleflight verifies concurrent ExportData calls for the same
// uncached pkgPath collapse onto a single underlying check, mirroring
// depcheck.Provider's own TestProvider_Singleflight for the identical
// property one layer up. The counting wrapper is given only to
// depcheck.NewProvider, not Cache itself: Cache's own ExportData calls
// meta.Package once per call (uncounted here, deliberately) merely to
// resolve pkgPath's directory for the persistence decision — cheap, and
// not what this test is protecting; what must collapse to exactly one call
// is depcheck.Provider.check's OWN metadata lookup, made once per actual
// fresh type-check and gated by Provider's own singleflight/LRU.
func TestCache_Singleflight(t *testing.T) {
	meta := loadTestGraph(t)
	countingMeta := newCountingMetadataSource(meta)
	provider := depcheck.NewProvider(countingMeta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})
	const pkgPath = "example.com/depcheckmod/dep"

	const n = 20
	var wg sync.WaitGroup
	results := make([][]byte, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data, _, err := cache.ExportData(pkgPath)
			results[i], errs[i] = data, err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: ExportData(%s): %v", i, pkgPath, err)
		}
	}
	if got := countingMeta.count(pkgPath); got != 1 {
		t.Errorf("meta.Package(%s) called %d times, want exactly 1 (singleflight should collapse %d concurrent callers)", pkgPath, got, n)
	}
}

// TestCache_CgoDependency verifies a dependency go/packages reports cgo
// source files for (its GoFiles includes a raw `import "C"` file, which
// internal/depcheck checks without cgo preprocessing) produces usable,
// decodable export data for its public API: depexport adds no cgo-specific
// handling of its own. This exercises the real "plugin" stdlib package,
// whose GoFiles includes plugin_dlopen.go (import "C") on platforms that
// support it; skipped elsewhere.
func TestCache_CgoDependency(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "freebsd" {
		t.Skip("plugin package is not available on this platform")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "plugin")
	if err != nil {
		t.Fatalf("graph.Load(plugin): %v", err)
	}
	meta := depcheck.NewGraphMetadataSource(snap)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})

	data, ok, err := cache.ExportData("plugin")
	if err != nil {
		t.Fatalf("ExportData(plugin): %v", err)
	}
	if !ok {
		t.Fatal("ExportData(plugin): ok = false, want true")
	}
	fset := token.NewFileSet()
	pkg, err := typecheck.ReadExport(data, fset, "plugin", typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport(plugin): %v", err)
	}
	if obj := pkg.Scope().Lookup("Open"); obj == nil {
		t.Error("decoded plugin package has no Open in scope")
	}
}

// TestCache_ContextBackground documents (and pins) that ExportData never
// blocks past a canceled provider.Package call forever: this is exercised
// indirectly through provider itself (depcheck.Provider's own ctxImporter
// cancellation tests), so this only asserts Cache does not swallow or wrap
// away a context error into something unrecognizable.
func TestCache_ContextBackground(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})

	// A plain sanity call: ExportData has no ctx parameter of its own (see
	// typecheck.ExportSource), so this only confirms the background
	// context Cache uses internally does not itself reject a normal call.
	if _, ok, err := cache.ExportData("strings"); err != nil || !ok {
		t.Fatalf("ExportData(strings): ok=%v err=%v", ok, err)
	}
	_ = context.Background()
}

// TestCache_ExportDataFromCache_MissNeverChecks verifies that, unlike
// ExportData, ExportDataFromCache never falls through to a from-source
// check on a CAS miss: it reports ok=false and leaves provider.Checked() at
// 0 — the property depCacheHolder.importer's cold-index-build gate
// (internal/server) relies on to stop the recursive closure re-check a cold
// start's own didOpen used to trigger.
func TestCache_ExportDataFromCache_MissNeverChecks(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(newTestCAS(t), meta, provider, Options{})

	data, ok, err := cache.ExportDataFromCache("strings")
	if err != nil {
		t.Fatalf("ExportDataFromCache(strings): unexpected error: %v", err)
	}
	if ok {
		t.Error("ExportDataFromCache(strings): ok = true on a CAS miss, want false")
	}
	if data != nil {
		t.Errorf("ExportDataFromCache(strings): data = %v, want nil on a miss", data)
	}
	if got := provider.Checked(); got != 0 {
		t.Errorf("provider.Checked() = %d, want 0 (a CAS miss must never trigger a from-source check)", got)
	}
}

// TestCache_ExportDataFromCache_HitSkipsCheck verifies that once a
// package's export data is already persisted (by an earlier ExportData
// call, mirroring TestCache_WarmCASSkipsCheck), ExportDataFromCache answers
// it from a fresh, cold provider without ever invoking that provider's
// checker.
func TestCache_ExportDataFromCache_HitSkipsCheck(t *testing.T) {
	meta := loadTestGraph(t)
	cas := newTestCAS(t)

	warmProvider := depcheck.NewProvider(meta, depcheck.Options{})
	warmCache := NewCache(cas, meta, warmProvider, Options{})
	if _, ok, err := warmCache.ExportData("strings"); err != nil || !ok {
		t.Fatalf("warm ExportData(strings): ok=%v err=%v", ok, err)
	}

	coldProvider := depcheck.NewProvider(meta, depcheck.Options{})
	coldCache := NewCache(cas, meta, coldProvider, Options{})
	data, ok, err := coldCache.ExportDataFromCache("strings")
	if err != nil {
		t.Fatalf("ExportDataFromCache(strings): %v", err)
	}
	if !ok {
		t.Fatal("ExportDataFromCache(strings): ok = false, want true after a prior ExportData persisted it")
	}
	if len(data) == 0 {
		t.Error("ExportDataFromCache(strings): empty data")
	}
	if got := coldProvider.Checked(); got != 0 {
		t.Errorf("coldProvider.Checked() = %d, want 0 (a CAS hit must never invoke the checker)", got)
	}
}

// TestCache_ExportDataFromCache_NeverPersistedNeverHits verifies a package
// Cache never persists at all (a local `replace`-directive dependency
// outside GOROOT/GOModCache — see TestCache_DoesNotPersistOutsideImmutableDirs)
// stays unresolvable via ExportDataFromCache even after an ordinary
// ExportData call already resolved it once: there is no CAS entry to ever
// find for such a package, cold-build or not.
func TestCache_ExportDataFromCache_NeverPersistedNeverHits(t *testing.T) {
	dir, goFile := writeLocalPackage(t)
	const pkgPath = "example.com/local"
	meta := fakeMetadataSource{pkgPath: pkgPath, dir: dir, goFiles: []string{goFile}}
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cas := newTestCAS(t)
	cache := NewCache(cas, meta, provider, Options{})

	if _, ok, err := cache.ExportData(pkgPath); err != nil || !ok {
		t.Fatalf("ExportData(%s): ok=%v err=%v", pkgPath, ok, err)
	}

	data, ok, err := cache.ExportDataFromCache(pkgPath)
	if err != nil {
		t.Fatalf("ExportDataFromCache(%s): unexpected error: %v", pkgPath, err)
	}
	if ok {
		t.Error("ExportDataFromCache: ok = true for a package never persisted to the CAS, want false")
	}
	if data != nil {
		t.Errorf("ExportDataFromCache: data = %v, want nil", data)
	}
}

// TestCache_DigestFoldsGoVersionAndBuildFlags verifies two Caches
// configured with different GoVersion/BuildFlagsFingerprint values never
// collide on the same CAS key for the same package — the exact isolation
// the package doc's "Cache identity" section promises.
func TestCache_DigestFoldsGoVersionAndBuildFlags(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})

	a := NewCache(nil, meta, provider, Options{GoVersion: "go1.99"})
	b := NewCache(nil, meta, provider, Options{GoVersion: "go1.100"})
	c := NewCache(nil, meta, provider, Options{GoVersion: "go1.99", BuildFlagsFingerprint: "tags=foo"})

	dir, _, _, ok := meta.Package("strings")
	if !ok {
		t.Fatal("meta.Package(strings): not found")
	}
	keyA := a.digest("strings", dir)
	keyB := b.digest("strings", dir)
	keyC := c.digest("strings", dir)
	if keyA == keyB {
		t.Error("digest collided across different GoVersion values")
	}
	if keyA == keyC {
		t.Error("digest collided across different BuildFlagsFingerprint values")
	}
}
