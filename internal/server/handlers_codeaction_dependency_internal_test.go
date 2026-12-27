package server

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/check"
)

// readFrom returns a package read from the single file of dir, holding content.
func readFrom(t *testing.T, dir, content string) *check.CheckedPackage {
	t.Helper()
	path := filepath.Join(dir, "p.go")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, content, 0)
	if err != nil {
		t.Fatal(err)
	}
	return check.FromSource("p", dir, fset, []*ast.File{f}, types.NewPackage("p", "p"), &types.Info{}, map[string][]byte{path: []byte(content)})
}

func TestDependencyCache_Get(t *testing.T) {
	var c dependencyCache
	dir := t.TempDir()
	cp := readFrom(t, dir, "package p\n")
	c.put("p", cp)
	if got, ok := c.get("p"); !ok || got != cp {
		t.Errorf("get = %p, %v; want %p", got, ok, cp)
	}
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte("package p\n\nvar V int\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.get("p"); ok {
		t.Error("get returns a package whose file changed")
	}
}

func TestDependencyCache_Put(t *testing.T) {
	var c dependencyCache
	cp := readFrom(t, t.TempDir(), "package p\n")
	name := func(i int) string { return fmt.Sprintf("p%d", i) }
	for i := range dependencyCacheCap {
		c.put(name(i), cp)
	}
	// Asking for the first makes the second the least recently used.
	if _, ok := c.get(name(0)); !ok {
		t.Fatal("get(p0) finds nothing")
	}
	c.put(name(dependencyCacheCap), cp)
	for i := range dependencyCacheCap + 1 {
		if _, ok := c.get(name(i)); ok != (i != 1) {
			t.Errorf("get(%s) = %v", name(i), ok)
		}
	}
}
