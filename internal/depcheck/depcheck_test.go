package depcheck

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"golang.org/x/tools/go/types/objectpath"
)

// loadTestGraph loads depcheck's own tiny fixture module (testdata/module)
// as a real *graph.Snapshot — the same Phase 1 mechanism production code
// uses (Tests: true, full transitive closure) — and wraps it as a
// MetadataSource.
func loadTestGraph(t *testing.T) MetadataSource {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	return NewGraphMetadataSource(snap)
}

// loadManyLeafGraph loads testdata/manyleaf, a fixture of N independent,
// import-free packages (leaf0..leaf11) used by
// TestProvider_LRUEviction_BoundsMemory: with zero imports, each package's
// own transitive closure is itself alone, so nothing beyond its own brief
// in-flight pin (released once its own Package call returns) keeps it
// cached — unlike a real stdlib package, whose own transitive closure
// pulls in dozens of shared support packages that would otherwise dominate
// Len() and make "did eviction actually bound memory" unmeasurable.
func loadManyLeafGraph(t *testing.T) MetadataSource {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "manyleaf"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	return NewGraphMetadataSource(snap)
}

// declIdentInFile returns the (line, column) of name's top-level declaring
// identifier in path, parsed independently of any Provider — the
// ground-truth position TestProvider_StdlibExactPosition checks the
// Provider's own result against.
func declIdentInFile(t *testing.T, path, name string) (line, col int) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var found *ast.Ident
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name == name {
				found = d.Name
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == name {
					found = ts.Name
				}
			}
		}
	}
	if found == nil {
		t.Fatalf("no top-level func/type declaration named %q in %s", name, path)
	}
	p := fset.Position(found.Pos())
	return p.Line, p.Column
}

// TestProvider_StdlibExactPosition verifies the central precision claim: a
// Provider-checked stdlib package's declaration positions are byte-exact
// (real line AND column), not export data's line-only encoding. The
// expected position is derived independently, by parsing the real GOROOT
// file's content directly, rather than hardcoded — so this stays correct
// across Go versions that reformat or move these declarations.
func TestProvider_StdlibExactPosition(t *testing.T) {
	meta := loadTestGraph(t)
	p := NewProvider(meta, Options{})

	cp, err := p.Package(context.Background(), "strings")
	if err != nil {
		t.Fatalf("Package(strings): %v", err)
	}

	tests := []string{"Builder", "Join"}
	for _, name := range tests {
		t.Run(name, func(t *testing.T) {
			obj := cp.Types().Scope().Lookup(name)
			if obj == nil {
				t.Fatalf("strings.%s not found in checked package scope", name)
			}
			if !obj.Pos().IsValid() {
				t.Fatalf("strings.%s has no valid position", name)
			}
			got := p.FileSet().Position(obj.Pos())
			wantLine, wantCol := declIdentInFile(t, got.Filename, name)
			if got.Line != wantLine || got.Column != wantCol {
				t.Errorf("strings.%s position = %d:%d, want %d:%d (from parsing %s directly)", name, got.Line, got.Column, wantLine, wantCol, got.Filename)
			}
		})
	}
}

// TestProvider_Decl_UnexportedScopeLookup covers Decl's fallback path: an
// unexported object objectpath cannot encode a path for (see resolveObject's
// doc), resolved instead by a package-level scope lookup by name. obj is
// deliberately resolved from a SEPARATE Provider's independent check of the
// same package — simulating a caller (like the workspace side of
// DependencyDefinition) that resolved obj against some OTHER *types.Package
// instance for this import path, exactly the instance-boundary Decl exists
// to cross.
func TestProvider_Decl_UnexportedScopeLookup(t *testing.T) {
	meta := loadTestGraph(t)
	ctx := context.Background()
	const pkgPath = "example.com/depcheckmod/dep"

	other := NewProvider(meta, Options{})
	otherCP, err := other.Package(ctx, pkgPath)
	if err != nil {
		t.Fatalf("Package(%s) on the other provider: %v", pkgPath, err)
	}
	obj := otherCP.Types().Scope().Lookup("secret")
	if obj == nil {
		t.Fatal("dep.secret not found in the other provider's checked package scope")
	}
	if obj.Exported() {
		t.Fatal("dep.secret is exported, want unexported (test fixture invariant)")
	}

	p := NewProvider(meta, Options{})
	id, fset, err := p.Decl(ctx, pkgPath, obj)
	if err != nil {
		t.Fatalf("Decl: %v", err)
	}
	if id.Name != "secret" {
		t.Errorf("Decl returned identifier %q, want %q", id.Name, "secret")
	}
	if fset != p.FileSet() {
		t.Error("Decl returned a *token.FileSet other than p's own FileSet")
	}
	pos := fset.Position(id.Pos())
	if !filepath.IsAbs(pos.Filename) || filepath.Base(filepath.Dir(pos.Filename)) != "dep" {
		t.Errorf("Filename = %q, want an absolute path inside the dep fixture package's directory", pos.Filename)
	}
}

// TestProvider_LRUEviction_BoundsMemory is the fixture-scale confirmation
// that the pin invariant (see lru.go's put doc) still bounds memory: a
// package pinned only for as long as SOMETHING still cached references it
// is not the same as a package pinned forever. Checking far more stdlib
// packages than Cap, one at a time (each call's own in-flight closureScope
// pin releasing before the next starts), must still leave old, now
// unreferenced entries evictable — Len() stays well below the total number
// of distinct packages ever resolved, and the very first package checked
// becomes a fresh re-check again once nothing pins it anymore.
func TestProvider_LRUEviction_BoundsMemory(t *testing.T) {
	meta := loadManyLeafGraph(t)
	const capN = 3
	p := NewProvider(meta, Options{Cap: capN})
	ctx := context.Background()

	pkgPaths := []string{
		"example.com/manyleaf/leaf0", "example.com/manyleaf/leaf1", "example.com/manyleaf/leaf2",
		"example.com/manyleaf/leaf3", "example.com/manyleaf/leaf4", "example.com/manyleaf/leaf5",
		"example.com/manyleaf/leaf6", "example.com/manyleaf/leaf7", "example.com/manyleaf/leaf8",
		"example.com/manyleaf/leaf9", "example.com/manyleaf/leaf10", "example.com/manyleaf/leaf11",
	}

	if _, err := p.Package(ctx, pkgPaths[0]); err != nil {
		t.Fatalf("Package(%s): %v", pkgPaths[0], err)
	}
	checkedAfterFirst := p.Checked()
	if _, err := p.Package(ctx, pkgPaths[0]); err != nil {
		t.Fatalf("Package(%s) repeated: %v", pkgPaths[0], err)
	}
	if got := p.Checked(); got != checkedAfterFirst {
		t.Errorf("Checked() = %d after asking for %s again, want a cache hit and %d", got, pkgPaths[0], checkedAfterFirst)
	}

	for _, pkgPath := range pkgPaths[1:] {
		if _, err := p.Package(ctx, pkgPath); err != nil {
			t.Fatalf("Package(%s): %v", pkgPath, err)
		}
	}

	if got, total := p.Len(), len(pkgPaths); got >= total {
		t.Errorf("Len() = %d after checking %d distinct packages one at a time, want < %d: old, unreferenced entries should have become evictable, not retained forever", got, total, total)
	}

	// pkgPaths[0]'s own in-flight closureScope pin (and any transitive
	// dependency pin a later package might briefly have placed on it)
	// released long ago; nothing still cached depends on it, so it must be
	// evictable again by now, and a repeat request re-checks it from
	// scratch.
	if _, err := p.Package(ctx, pkgPaths[0]); err != nil {
		t.Fatalf("Package(%s) again: %v", pkgPaths[0], err)
	}
	if got := p.Checked(); got <= checkedAfterFirst {
		t.Errorf("Checked() = %d, want > %d (%s should have become evictable once nothing referenced it anymore, and re-checked here)", got, checkedAfterFirst, pkgPaths[0])
	}
}

// countingMetadataSource wraps a MetadataSource, counting how many times
// Package is called for each import path — used to prove singleflight
// actually collapsed N concurrent callers for the same path onto a single
// underlying check, not just that they happened to observe the same result.
type countingMetadataSource struct {
	MetadataSource
	mu     sync.Mutex
	counts map[string]int
}

func newCountingMetadataSource(inner MetadataSource) *countingMetadataSource {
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

// TestProvider_Singleflight verifies that many concurrent Package calls for
// the SAME uncached package collapse onto a single underlying check
// (singleflight), rather than each independently parsing and type-checking
// it: countingMetadataSource.Package (the only way Provider.check learns a
// package's metadata) is called exactly once for the target path despite
// 20 concurrent callers, and every caller observes the identical
// *CheckedPackage instance.
func TestProvider_Singleflight(t *testing.T) {
	meta := newCountingMetadataSource(loadTestGraph(t))
	p := NewProvider(meta, Options{})
	ctx := context.Background()
	const pkgPath = "example.com/depcheckmod/dep"

	const n = 20
	var wg sync.WaitGroup
	results := make([]*CheckedPackage, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = p.Package(ctx, pkgPath)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: Package(%s): %v", i, pkgPath, err)
		}
	}
	for i := 1; i < n; i++ {
		if results[i] != results[0] {
			t.Errorf("goroutine %d got a different *CheckedPackage than goroutine 0", i)
		}
	}
	if got := meta.count(pkgPath); got != 1 {
		t.Errorf("MetadataSource.Package(%s) called %d times, want exactly 1 (singleflight should collapse %d concurrent callers)", pkgPath, got, n)
	}
}

// TestProvider_TestOnlyDependency verifies a Provider can check a
// test-only dependency (here, "testing" itself) purely from Phase 1's graph
// metadata — the graph includes test variants (internal/graph's package
// doc), so "testing" is known even though nothing in this fixture module's
// non-test code imports it.
func TestProvider_TestOnlyDependency(t *testing.T) {
	meta := loadTestGraph(t)
	p := NewProvider(meta, Options{})

	cp, err := p.Package(context.Background(), "testing")
	if err != nil {
		t.Fatalf("Package(testing): %v", err)
	}
	if obj := cp.Types().Scope().Lookup("T"); obj == nil {
		t.Error("testing.T not found in checked package scope")
	}
}

// TestProvider_DocAt verifies DocAt returns the real, ParseComments-parsed
// doc comment for an exported declaration — the mechanism
// internal/server.crossPackageDoc uses to answer a workspace file's hover
// into a dependency (task item 2), unlike export data, which carries no
// doc comment at all.
func TestProvider_DocAt(t *testing.T) {
	meta := loadTestGraph(t)
	ctx := context.Background()
	const pkgPath = "example.com/depcheckmod/dep"

	p := NewProvider(meta, Options{})
	cp, err := p.Package(ctx, pkgPath)
	if err != nil {
		t.Fatalf("Package(%s): %v", pkgPath, err)
	}
	obj := cp.Types().Scope().Lookup("Greet")
	if obj == nil {
		t.Fatal("dep.Greet not found in the checked package scope")
	}
	objPath, err := objectpath.For(obj)
	if err != nil {
		t.Fatalf("objectpath.For(Greet): %v", err)
	}

	doc, err := p.DocAt(ctx, pkgPath, string(objPath))
	if err != nil {
		t.Fatalf("DocAt(%s, %s): %v", pkgPath, objPath, err)
	}
	const want = "Greet returns a greeting for name, built with strings.Builder.\n"
	if doc != want {
		t.Errorf("DocAt(Greet) = %q, want %q", doc, want)
	}
}

// TestProvider_DocAt_NotFound verifies DocAt reports an error, rather than
// panicking or silently returning "", for an objPath that does not resolve
// against pkgPath's checked package.
func TestProvider_DocAt_NotFound(t *testing.T) {
	meta := loadTestGraph(t)
	p := NewProvider(meta, Options{})

	if _, err := p.DocAt(context.Background(), "example.com/depcheckmod/dep", "NoSuchSymbol"); err == nil {
		t.Error("DocAt for a nonexistent objPath returned no error, want one")
	}
}

// chainIndexMetadataSource serves a synthetic linear import chain
// "test/pkg0" -> "test/pkg1" -> ... -> "test/pkg{n-1}", each package's
// single Go file written to dir by writeChainFixture, for
// TestProvider_Check_ContextCanceledMidClosure: a deep-enough closure that
// canceling ctx partway through is observable as "the descent stopped",
// not just "the whole thing finished, error or not". cancelAfter, if > 0,
// cancels ctx the instant the cancelAfter'th Package call is made — always
// the metadata lookup for the NEXT package check is about to descend
// into, so this pins exactly how far the closure got before the ctxImporter
// checkpoint (see its doc) should stop it.
type chainIndexMetadataSource struct {
	dir         string
	n           int
	cancelAfter int32
	cancel      context.CancelFunc

	calls int32
}

func (c *chainIndexMetadataSource) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	i, ok := chainIndex(pkgPath)
	if !ok || i >= c.n {
		return "", nil, nil, false
	}
	if n := atomic.AddInt32(&c.calls, 1); c.cancelAfter > 0 && n == c.cancelAfter {
		c.cancel()
	}
	var imp []string
	if i+1 < c.n {
		imp = []string{chainPkgPath(i + 1)}
	}
	return c.dir, []string{filepath.Join(c.dir, chainFileName(i))}, imp, true
}

const chainPkgPrefix = "test/pkg"

func chainPkgPath(i int) string  { return fmt.Sprintf("%s%d", chainPkgPrefix, i) }
func chainFileName(i int) string { return fmt.Sprintf("pkg%d.go", i) }
func chainPkgName(i int) string  { return fmt.Sprintf("pkg%d", i) }

// chainIndex parses pkgPath produced by chainPkgPath back into its index.
func chainIndex(pkgPath string) (int, bool) {
	if !strings.HasPrefix(pkgPath, chainPkgPrefix) {
		return 0, false
	}
	i, err := strconv.Atoi(strings.TrimPrefix(pkgPath, chainPkgPrefix))
	if err != nil {
		return 0, false
	}
	return i, true
}

// chainFixtureLen is the length of the chain
// TestProvider_Check_ContextCanceledMidClosure builds.
const chainFixtureLen = 20

// writeChainFixture writes chainFixtureLen .go files to dir, package i
// importing package i+1 (the last package imports nothing), matching
// chainIndexMetadataSource's own view of the chain.
func writeChainFixture(t *testing.T, dir string) {
	t.Helper()
	for i := range chainFixtureLen {
		var imp string
		if i+1 < chainFixtureLen {
			imp = fmt.Sprintf("import _ %q\n", chainPkgPath(i+1))
		}
		src := fmt.Sprintf("package %s\n\n%svar X = %d\n", chainPkgName(i), imp, i)
		path := filepath.Join(dir, chainFileName(i))
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

// TestProvider_Check_ContextCanceledMidClosure verifies that check aborts
// promptly once ctx is canceled partway through a deep import closure,
// instead of continuing to check every remaining package in the chain —
// the correctness half of the ctxImporter fix (see its doc): a query whose
// caller has already given up must stop burning CPU on packages it will
// never need, not run the recursive descent to completion regardless.
func TestProvider_Check_ContextCanceledMidClosure(t *testing.T) {
	const cancelAfter = 5 // cancel while resolving pkg4, well before the chain's end
	dir := t.TempDir()
	writeChainFixture(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	meta := &chainIndexMetadataSource{dir: dir, n: chainFixtureLen, cancelAfter: cancelAfter, cancel: cancel}
	p := NewProvider(meta, Options{})

	_, err := p.Package(ctx, chainPkgPath(0))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Package(%s) error = %v, want context.Canceled", chainPkgPath(0), err)
	}
	if got := atomic.LoadInt32(&meta.calls); got != cancelAfter {
		t.Errorf("MetadataSource.Package called %d times, want exactly %d (the closure should have stopped at cancellation, never reaching later packages in the chain)", got, cancelAfter)
	}
}

// TestRecommendedCap pins the fix for the indexer driving peak RSS past its
// safety cap on a large, protobuf-heavy workspace: RecommendedCap used to
// return nonRootCount unconditionally once it exceeded DefaultCap — sizing
// the LRU to hold every non-root package a workspace's root packages
// transitively import, LIVE, for the run's entire duration, regardless of
// how large that count grew. It must now bound the cap to a size that scales
// with parallelism (concurrent work actually in flight), never with
// nonRootCount alone, while still never exceeding nonRootCount itself (a
// small workspace gains nothing from a cap larger than its own closure) and
// never dropping below DefaultCap (see its own doc for that floor's
// reasoning).
func TestRecommendedCap(t *testing.T) {
	tests := []struct {
		name         string
		nonRootCount int
		parallelism  int
		want         int
	}{
		{name: "tiny workspace floors at DefaultCap", nonRootCount: 5, parallelism: 4, want: DefaultCap},
		{name: "small workspace returns its own count", nonRootCount: 100, parallelism: 4, want: 100},
		{name: "large workspace is capped, not sized to nonRootCount", nonRootCount: 50_000, parallelism: 7, want: max(DefaultCap, 7*batchCapPerWorker)},
		{name: "cap scales with parallelism", nonRootCount: 50_000, parallelism: 32, want: 32 * batchCapPerWorker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RecommendedCap(tt.nonRootCount, tt.parallelism); got != tt.want {
				t.Errorf("RecommendedCap(%d, %d) = %d, want %d", tt.nonRootCount, tt.parallelism, got, tt.want)
			}
		})
	}
}
