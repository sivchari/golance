package depexport

import (
	"context"
	"fmt"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
)

// Everything a closure hands out is of one set: a path has one identity however
// it is reached, whether it was checked from source or, the second time round,
// decoded because it is persisted.
func TestClosure_Package_OneIdentityPerPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cgo := "package c\n\n// #include <stdlib.h>\nimport \"C\"\n\n// T is exported by a cgo package.\ntype T struct{ N int }\n"
	uses := "package %s\n\nimport (\n\t\"strings\"\n\n\t\"example.com/m/c\"\n\t\"example.com/m/dep\"\n)\n\nvar (\n\tD dep.T\n\tC c.T\n\tS strings.Builder\n)\n"
	writeTree(t, root, map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.26\n",
		"c/c.go":     cgo,
		"dep/dep.go": "package dep\n\nimport \"strings\"\n\n// T holds a Builder.\ntype T struct{ B strings.Builder }\n",
		"a/a.go":     fmt.Sprintf(uses, "a"),
		"b/b.go":     fmt.Sprintf(uses, "b"),
	})
	meta := loadDir(t, root)
	cas := newTestCAS(t)
	for _, round := range []string{"empty cache", "persisted dependencies"} {
		closure := NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{}).NewClosure(context.Background())
		awaitPersisting(t, closure)
		get := func(path string) *types.Package {
			t.Helper()
			pkg, ok, err := closure.Package(path)
			if err != nil || !ok {
				t.Fatalf("%s: Package(%s): ok=%t err=%v", round, path, ok, err)
			}
			return pkg
		}
		a, b := get("example.com/m/a"), get("example.com/m/b")
		for _, imported := range []struct{ name, path string }{
			{"D", "example.com/m/dep"},
			{"C", "example.com/m/c"},
			{"S", "strings"},
		} {
			want := get(imported.path)
			for _, user := range []*types.Package{a, b} {
				named, ok := user.Scope().Lookup(imported.name).Type().(*types.Named)
				if !ok {
					t.Fatalf("%s: %s.%s has no named type", round, user.Name(), imported.name)
				}
				if got := named.Obj().Pkg(); got != want {
					t.Errorf("%s: the package of %s.%s is another instance of %s", round, user.Name(), imported.name, imported.path)
				}
			}
		}
		if get("example.com/m/a") != a {
			t.Errorf("%s: asking again gave another instance", round)
		}
		if err := closure.Start([]string{"example.com/m/a", "example.com/m/b"})(context.Background()); err != nil {
			t.Fatalf("%s: wait: %v", round, err)
		}
	}
}

// An unknown package is not an error, and a closure whose context ended says so.
func TestClosure_Package_UnknownAndCanceled(t *testing.T) {
	t.Parallel()
	meta := loadTestGraph(t)
	c := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
	ctx, cancel := context.WithCancel(context.Background())
	closure := c.NewClosure(ctx)
	if pkg, ok, err := closure.Package("example.com/unknown"); err != nil || ok || pkg != nil {
		t.Errorf("Package(unknown) = %v, %t, %v; want nothing", pkg, ok, err)
	}
	cancel()
	if _, _, err := closure.Package("strings"); err == nil {
		t.Error("Package after cancel succeeded")
	}
}
