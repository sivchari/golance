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

func funcSignature(t *testing.T, pkg *types.Package, name string) *types.Signature {
	t.Helper()
	sig, ok := pkg.Scope().Lookup(name).Type().(*types.Signature)
	if !ok {
		t.Fatalf("%s.%s is not a function", pkg.Path(), name)
	}
	return sig
}

// l is only ever decoded as the incomplete placeholder b and c refer to, and
// both must keep referring to the same one after b is invalidated.
func TestCache_Invalidate_KeepsTheIdentityOfSharedPlaceholders(t *testing.T) {
	fset := token.NewFileSet()
	source := mapImporter{}
	blobs := map[string][]byte{}
	for _, p := range [][2]string{
		{"l", "package l\ntype T struct{ N int }\n"},
		{"b", "package b\nimport \"l\"\nfunc Take(l.T) {}\n"},
		{"c", "package c\nimport \"l\"\nfunc New() l.T { return l.T{} }\n"},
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
	decodeFset := token.NewFileSet()
	load := func(cache *typecheck.Cache, path string) *types.Package {
		pkg, err := typecheck.ReadExport(blobs[path], decodeFset, path, cache)
		if err != nil {
			t.Fatalf("ReadExport %s: %v", path, err)
		}
		return pkg
	}

	cache := typecheck.NewCache()
	c := load(cache, "c")
	b := load(cache, "b")
	next := cache.Invalidate([]string{"b"})

	if load(next, "c") != c {
		t.Error("c, which does not import b, was not kept")
	}
	again := load(next, "b")
	if again == b {
		t.Error("b was kept")
	}
	result := funcSignature(t, c, "New").Results().At(0).Type()
	param := funcSignature(t, again, "Take").Params().At(0).Type()
	if !types.Identical(result, param) {
		t.Errorf("c's %s and b's %s are no longer one type", result, param)
	}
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
