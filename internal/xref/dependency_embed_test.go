package xref

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depindex"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// generateEmbeddersModule writes a module whose packages' types embed a
// dependency's type with many methods, as Kubernetes API types embed
// metav1.ObjectMeta, beside interfaces embedding the matching interface.
func generateEmbeddersModule(tb testing.TB, methods, packages int) string {
	tb.Helper()
	var dep strings.Builder
	dep.WriteString("package dep\n\ntype Meta struct{}\n\n")
	for i := range methods {
		fmt.Fprintf(&dep, "func (Meta) M%d() {}\n", i)
	}
	dep.WriteString("\ntype Object interface {\n")
	for i := range methods {
		fmt.Fprintf(&dep, "\tM%d()\n", i)
	}
	dep.WriteString("}\n")
	files := map[string]string{
		"go.mod":     "module example.com/w\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
		"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
		"dep/dep.go": dep.String(),
		"w.go":       "package w\n\nimport \"example.com/dep\"\n\nvar _ dep.Meta\n",
	}
	for i := range packages {
		files[fmt.Sprintf("p%d/p.go", i)] = fmt.Sprintf("package p%d\n\nimport \"example.com/dep\"\n\ntype T struct{ dep.Meta }\n\ntype U struct{ dep.Meta }\n\ntype I interface {\n\tdep.Object\n\tExtra()\n}\n\ntype J interface{ M0() }\n", i)
	}
	root, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	return root
}

// newEmbeddersResolver indexes a generateEmbeddersModule and returns a
// Resolver over it, the directory of its blobs and the position of the
// dependency type in w.go.
func newEmbeddersResolver(tb testing.TB, methods, packages int) (r *Resolver, casDir, file string, line, col int) {
	tb.Helper()
	root := generateEmbeddersModule(tb, methods, packages)
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		tb.Fatal(err)
	}
	db, err := store.Open(filepath.Join(tb.TempDir(), "index.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	casDir = filepath.Join(tb.TempDir(), "cas")
	cas, err := store.OpenCAS(casDir)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := index.Build(context.Background(), snap, db, cas, &index.Options{}); err != nil {
		tb.Fatal(err)
	}
	provider := depcheck.NewProvider(depcheck.NewGraphMetadataSource(snap), depcheck.Options{})
	r = New(db, cas, snap, false, WithDependencies(provider), WithMethodSets(depindex.NewLazy(snap, os.ReadFile)))
	file = filepath.Join(root, "w.go")
	line, col = benchIdentPos(tb, file, "Meta")
	return r, casDir, file, line, col
}

// TestImplementation_DependencyTypeReadsEachBlobOnce asserts that the method
// entries of a package, which a query asks for once per candidate and method
// name, are read from its blob once.
func TestImplementation_DependencyTypeReadsEachBlobOnce(t *testing.T) {
	r, casDir, file, line, col := newEmbeddersResolver(t, 3, 2)
	ctx := context.Background()
	first, err := r.Implementation(ctx, file, line, col)
	if err != nil {
		t.Fatalf("Implementation: %v", err)
	}
	// J and dep.Object, which the embedding types satisfy.
	if len(first) != 3 {
		t.Fatalf("Implementation = %v, want dep.Object and each package's J", first)
	}
	if err := os.RemoveAll(casDir); err != nil {
		t.Fatal(err)
	}

	again, err := r.Implementation(ctx, file, line, col)
	if err != nil {
		t.Fatalf("Implementation without the blobs: %v", err)
	}
	if !slices.Equal(again, first) {
		t.Errorf("Implementation without the blobs = %v, want %v", again, first)
	}
}

// BenchmarkImplementationOfADependencyType measures Implementation on a
// dependency type that many workspace types embed.
func BenchmarkImplementationOfADependencyType(b *testing.B) {
	r, _, file, line, col := newEmbeddersResolver(b, 40, 60)

	b.ReportAllocs()
	found := 0
	for b.Loop() {
		locs, err := r.Implementation(context.Background(), file, line, col)
		if err != nil {
			b.Fatal(err)
		}
		found = len(locs)
	}
	b.ReportMetric(float64(found), "found")
}
