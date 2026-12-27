package typecheck_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

type mapImporter map[string]*types.Package

func (m mapImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return importer.Default().Import(path)
}

// An older Cache still decodes for the checks holding it, into placeholders the
// newer one shares, while the newer one decodes and invalidates. The race
// detector is what fails this test.
func TestCache_Invalidate_GenerationsShareAPlaceholderSafely(t *testing.T) {
	fset := token.NewFileSet()
	source := mapImporter{}
	blobs := map[string][]byte{}
	for _, p := range [][2]string{
		{"l", "package l\ntype A int\ntype B int\ntype C int\n"},
		{"a", "package a\nimport \"l\"\nfunc F(l.A) {}\n"},
		{"b", "package b\nimport \"l\"\nfunc F(l.B) {}\n"},
		{"c", "package c\nimport \"l\"\nfunc F(l.C) {}\n"},
	} {
		f, err := parser.ParseFile(fset, p[0]+".go", p[1], 0)
		if err != nil {
			t.Fatalf("parse %s: %v", p[0], err)
		}
		pkg, err := (&types.Config{Importer: source}).Check(p[0], fset, []*ast.File{f}, nil)
		if err != nil {
			t.Fatalf("check %s: %v", p[0], err)
		}
		source[p[0]] = pkg
		if blobs[p[0]], err = typecheck.WriteExport(pkg, fset); err != nil {
			t.Fatalf("WriteExport %s: %v", p[0], err)
		}
	}

	for range 20 {
		decodeFset := token.NewFileSet()
		load := func(cache *typecheck.Cache, path string) {
			if _, err := typecheck.ReadExport(blobs[path], decodeFset, path, cache); err != nil {
				t.Errorf("ReadExport %s: %v", path, err)
			}
		}
		older := typecheck.NewCache()
		load(older, "a") // l is now a placeholder holding A
		newer := older.Invalidate([]string{"unrelated"})

		var wg sync.WaitGroup
		wg.Go(func() { load(older, "b") })
		wg.Go(func() { load(newer, "c") })
		wg.Go(func() { newer.Invalidate([]string{"unrelated"}) })
		wg.Wait()
	}
}
