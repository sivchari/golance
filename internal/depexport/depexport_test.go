package depexport

import (
	"go/token"
	"os"
	"path/filepath"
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
// GOModCache, whose content is not identity-stable by directory path alone
// (see the package doc's "Cache identity" section).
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

// TestCache_DoesNotPersistOutsideImmutableDirs verifies a package the
// MetadataSource does not call a dependency, outside GOROOT and GOModCache, is
// resolved by ExportData but never written to the CAS.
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

	if cas.Has(cache.newWalker().node(pkgPath).key) {
		t.Error("CAS holds a blob for a non-GOROOT/GOModCache package; it should never be persisted")
	}
}

// TestCache_ResolveUnmemoized_AlreadyMemoized covers a flight that ends between
// a caller missing the memo and asking for the flight: the caller gets the
// memoized bytes instead of checking or writing again.
func TestCache_ResolveUnmemoized_AlreadyMemoized(t *testing.T) {
	for _, tt := range []struct {
		name string
		// src replaces the fixture's file, if not empty.
		src      string
		cas      bool
		complete bool
	}{
		{name: "with a CAS", cas: true, complete: true},
		{name: "without a CAS", complete: true},
		// Its export data is kept nowhere but the memo.
		{name: "incomplete", src: "package local\n\nfunc F() Missing { return nil }\n", cas: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, goFile := writeLocalPackage(t)
			if tt.src != "" {
				if err := os.WriteFile(goFile, []byte(tt.src), 0o600); err != nil {
					t.Fatalf("write %s: %v", goFile, err)
				}
			}
			const pkgPath = "example.com/local"
			meta := fakeMetadataSource{pkgPath: pkgPath, dir: dir, goFiles: []string{goFile}}
			var cas *store.CAS
			if tt.cas {
				cas = newTestCAS(t)
			}
			cache := NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{MemoizeForRun: true})
			first, complete, ok, err := cache.ExportDataComplete(pkgPath)
			if err != nil || !ok || complete != tt.complete || len(first) == 0 {
				t.Fatalf("ExportDataComplete(%s): len=%d complete=%v ok=%v err=%v", pkgPath, len(first), complete, ok, err)
			}

			got, complete, ok, err := cache.resolveUnmemoized(pkgPath)

			if err != nil || !ok || complete != tt.complete || len(got) == 0 {
				t.Fatalf("resolveUnmemoized(%s): len=%d complete=%v ok=%v err=%v", pkgPath, len(got), complete, ok, err)
			}
			if &got[0] != &first[0] {
				t.Error("resolveUnmemoized produced the export data again, want the memoized bytes")
			}
		})
	}
}

// TestCache_WarmCASSkipsCheck verifies that once a package's export data is in
// the CAS, a fresh Cache with a cold depcheck.Provider answers from it without
// type-checking: the point of persisting across sessions.
func TestCache_WarmCASSkipsCheck(t *testing.T) {
	meta := loadTestGraph(t)
	cas := newTestCAS(t)

	warm := depcheck.NewProvider(meta, depcheck.Options{})
	if _, ok, err := NewCache(cas, meta, warm, Options{}).ExportData("strings"); err != nil || !ok {
		t.Fatalf("warm ExportData(strings): ok=%v err=%v", ok, err)
	}
	if warm.Checked() == 0 {
		t.Fatal("warm provider.Checked() = 0, want this call to have type-checked strings")
	}

	for name, export := range map[string]func(*Cache, string) ([]byte, bool, error){
		"ExportData":          (*Cache).ExportData,
		"ExportDataFromCache": (*Cache).ExportDataFromCache,
	} {
		cold := depcheck.NewProvider(meta, depcheck.Options{})
		data, ok, err := export(NewCache(cas, meta, cold, Options{}), "strings")
		if err != nil || !ok || len(data) == 0 {
			t.Fatalf("cold %s(strings): len=%d ok=%v err=%v", name, len(data), ok, err)
		}
		if got := cold.Checked(); got != 0 {
			t.Errorf("cold provider.Checked() = %d after %s, want 0 on a warm CAS", got, name)
		}
	}
}

// countingMetadataSource wraps a depcheck.MetadataSource, counting how many
// times Package is called for each import path.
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
// uncached pkgPath share one check. Only the provider gets the counting
// source, and it asks it for pkgPath once per check.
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

// TestCache_DigestFoldsGoVersionAndBuildFlags verifies two Caches
// configured with different GoVersion/BuildFlagsFingerprint values never
// collide on the same CAS key for the same package — the exact isolation
// the package doc's "Cache identity" section promises.
func TestCache_DigestFoldsGoVersionAndBuildFlags(t *testing.T) {
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	key := func(opts Options) uint64 {
		return NewCache(nil, meta, provider, opts).newWalker().node("strings").key
	}

	base := key(Options{GoVersion: "go1.99"})
	if base == key(Options{GoVersion: "go1.100"}) {
		t.Error("key collided across different GoVersion values")
	}
	if base == key(Options{GoVersion: "go1.99", BuildFlagsFingerprint: "tags=foo"}) {
		t.Error("key collided across different BuildFlagsFingerprint values")
	}
}
