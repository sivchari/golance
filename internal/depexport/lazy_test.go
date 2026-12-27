package depexport

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

const lazyBase = `// Package base is imported by everything else.
package base

import "fmt"

type Shape interface {
	fmt.Stringer
	Area() int
}

type Number interface{ ~int | ~float64 }

type List[T any] struct{ items []T }

func (l *List[T]) Add(v T)  { l.items = append(l.items, v) }
func (l *List[T]) All() []T { return l.items }

type Square struct{ Side int }

func (s Square) Area() int      { return s.Side * s.Side }
func (s Square) String() string { return fmt.Sprint(s.Side) }

type Squares = List[Square]

func Sum[T Number](vs ...T) (sum T) {
	for _, v := range vs {
		sum += v
	}
	return sum
}
`

// lazyMid declares, over base's types, what makes a check of a dependent
// complete and instantiate them.
const lazyMid = `package mid%d

import "example.com/lazy/base"

type W struct {
	L  base.List[base.Square]
	A  base.Squares
	S  base.Shape
	Sq base.Square
}

type Grown interface {
	base.Shape
	Grow() *base.List[Grown]
}

type G[T base.Number] struct{ V T }

var (
	Total            = base.Sum(1, 2, %d)
	_     base.Shape = base.Square{}
)

func New() *base.List[int] { return nil }
`

// lazyModule writes a module in which many packages are checked at once against
// one, and top takes values from all of them.
func lazyModule(t *testing.T, mids int) (root, top string) {
	t.Helper()
	root = t.TempDir()
	files := map[string]string{
		"go.mod":       "module example.com/lazy\n\ngo 1.26\n",
		"base/base.go": lazyBase,
	}
	var imports, uses strings.Builder
	for i := range mids {
		files[fmt.Sprintf("mid%d/mid.go", i)] = fmt.Sprintf(lazyMid, i, i)
		fmt.Fprintf(&imports, "\t\"example.com/lazy/mid%d\"\n", i)
		fmt.Fprintf(&uses, `
var (
	_ base.List[base.Square] = mid%[1]d.W{}.L
	_ base.List[base.Square] = mid%[1]d.W{}.A
	_ base.Shape             = mid%[1]d.W{}.Sq
	_ *base.List[int]        = mid%[1]d.New()
	_ base.Shape             = mid%[1]d.Grown(nil)
	_                        = mid%[1]d.G[int]{V: mid%[1]d.Total}
)
`, i)
	}
	top = "package top\n\nimport (\n\t\"example.com/lazy/base\"\n" + imports.String() + ")\n" + uses.String()
	files["top/top.go"] = top
	writeTree(t, root, files)
	return root, top
}

// checkAgainst type-checks src with the imports decoded from what closure
// exports, all into one set, as the server does for an open file.
func checkAgainst(t *testing.T, closure *Closure, src string) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "top.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conf := types.Config{Importer: typecheck.NewImporter(fset, nil, closure, typecheck.NewCache()), Error: func(err error) { t.Error(err) }}
	_, _ = conf.Check("example.com/lazy/top", fset, []*ast.File{f}, nil)
}

// awaitPersisting keeps t from ending while what closure started is still being
// persisted: a closure hands out export data ahead of that. It is called after
// the CAS directory is made, for its cleanup to run before the removal.
func awaitPersisting(t *testing.T, closure *Closure) {
	t.Helper()
	t.Cleanup(func() {
		closure.mu.Lock()
		tasks := slices.Collect(maps.Values(closure.b.tasks))
		closure.mu.Unlock()
		for _, task := range tasks {
			<-task.done
		}
	})
}

// Packages checked from source are taken as they are by their dependents, and
// their export data is written only when asked for: what is then decoded has
// the types the dependents were checked with.
func TestClosure_DependentsTakeCheckedPackages(t *testing.T) {
	t.Parallel()
	const mids = 16
	root, top := lazyModule(t, mids)
	meta := loadDir(t, root)
	paths := []string{"example.com/lazy/base"}
	for i := range mids {
		paths = append(paths, fmt.Sprintf("example.com/lazy/mid%d", i))
	}
	tests := []struct {
		name string
		// each gives every check a decoded set of its own, so that each
		// decodes its imports.
		each bool
		// written is how many workspace packages have their export data
		// once all are checked.
		written int
	}{
		{name: "one set", written: 0},
		{name: "a set each", each: true, written: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
			closure := c.NewClosure(ctx)
			if tt.each {
				closure.b.budget = -1
			}
			if err := closure.Start(paths)(ctx); err != nil {
				t.Fatalf("wait: %v", err)
			}
			c.localMu.Lock()
			written := len(c.local)
			c.localMu.Unlock()
			if written != tt.written {
				t.Errorf("%d workspace packages have export data before any is asked for, want %d", written, tt.written)
			}
			// Dependencies are persisted by the time the wait ends.
			if _, ok, err := freshCache(c.cas, meta).ExportDataFromCache("fmt"); err != nil || !ok {
				t.Errorf("fmt not persisted: ok=%t err=%v", ok, err)
			}
			checkAgainst(t, closure, top)
		})
	}
}

// go/types makes up a package "C" for every check of a cgo package, which two
// of them taken as they are would bring into one set.
func TestClosure_ExportData_TwoCgoDependencies(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cgo := "package %s\n\n// #include <stdlib.h>\nimport \"C\"\n\ntype T struct{ N int }\n"
	writeTree(t, root, map[string]string{
		"go.mod":     "module example.com/cgo\n\ngo 1.26\n",
		"a/a.go":     fmt.Sprintf(cgo, "a"),
		"b/b.go":     fmt.Sprintf(cgo, "b"),
		"use/use.go": "package use\n\nimport (\n\t\"example.com/cgo/a\"\n\t\"example.com/cgo/b\"\n)\n\nvar (\n\tA a.T\n\tB b.T\n)\n",
		"top/top.go": "package top\n\nimport \"example.com/cgo/use\"\n\nvar N = use.A.N + use.B.N\n",
	})
	meta := loadDir(t, root)
	c := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
	closure := c.NewClosure(context.Background())
	for _, path := range []string{"example.com/cgo/use", "example.com/cgo/a", "example.com/cgo/b"} {
		data, ok, err := closure.ExportData(path)
		if err != nil || !ok {
			t.Fatalf("ExportData(%s): ok=%t err=%v", path, ok, err)
		}
		if _, err := typecheck.ReadExport(data, token.NewFileSet(), path, typecheck.NewCache()); err != nil {
			t.Errorf("ReadExport(%s): %v", path, err)
		}
	}
}

// Prefetch writes the export data of what is about to be asked for.
func TestClosure_Prefetch_WritesExportData(t *testing.T) {
	t.Parallel()
	root, _ := lazyModule(t, 2)
	meta := loadDir(t, root)
	c := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
	closure := c.NewClosure(context.Background())
	awaitPersisting(t, closure)
	closure.Prefetch(context.Background(), []string{"example.com/lazy/mid0", "example.com/lazy/mid1", "unsafe", "example.com/unknown"})
	c.localMu.Lock()
	defer c.localMu.Unlock()
	if got := len(c.local); got != 2 {
		t.Errorf("%d packages have export data, want the 2 prefetched", got)
	}
}
