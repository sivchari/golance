package typecheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// The packages of newLinkedExports. a refers to s; b names a.T but not s; p
// is only ever a placeholder and one of its types refers to s; viaT names that
// type and viaV another one of p's; a and c both name clock, which refers to
// nothing and stands for a dependency such as "time".
const (
	pathS     = "example.com/inv/s"
	pathClock = "example.com/inv/clock"
	pathA     = "example.com/inv/a"
	pathB     = "example.com/inv/b"
	pathC     = "example.com/inv/c"
	pathP     = "example.com/inv/p"
	pathViaT  = "example.com/inv/viat"
	pathViaV  = "example.com/inv/viav"
)

// newLinkedExports returns the export data of the packages above.
func newLinkedExports(t *testing.T) typecheck.ExportSource {
	t.Helper()
	blobs := blobSource{blobs: map[string][]byte{}}
	fset, cache := token.NewFileSet(), typecheck.NewCache()
	for _, pkg := range []struct{ path, src string }{
		{pathS, `package s; type U struct{ X int }`},
		{pathClock, `package clock; type Tick int`},
		{pathA, `package a; import ("example.com/inv/clock"; "example.com/inv/s"); type T struct{}; func Use(s.U, clock.Tick) {}`},
		{pathB, `package b; import "example.com/inv/a"; func New() a.T { return a.T{} }`},
		{pathC, `package c; import "example.com/inv/clock"; func Now() clock.Tick { return 0 }`},
		{pathP, `package p; import "example.com/inv/s"; type T struct{ F s.U }; type V int`},
		{pathViaT, `package viat; import "example.com/inv/p"; var X p.T`},
		{pathViaV, `package viav; import "example.com/inv/p"; var Y p.V`},
	} {
		f, err := parser.ParseFile(fset, pkg.path+".go", pkg.src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", pkg.path, err)
		}
		imp := typecheck.NewImporter(fset, blobs, nil, cache)
		checked, _, errs := typecheck.CheckPackage(fset, []*ast.File{f}, pkg.path, imp)
		if len(errs) != 0 {
			t.Fatalf("check %s: %v", pkg.path, errs)
		}
		blobs.blobs[pkg.path] = writeBlob(t, checked, fset)
	}
	return blobs
}

// decodeAll returns a Cache into which paths were imported in order.
func decodeAll(t *testing.T, fset *token.FileSet, all typecheck.ExportSource, paths ...string) *typecheck.Cache {
	t.Helper()
	cache := typecheck.NewCache()
	for _, path := range paths {
		probeCache(t, fset, cache, all, path)
	}
	return cache
}

// declared returns the type of the object path declares as name.
func declared(t *testing.T, fset *token.FileSet, cache *typecheck.Cache, all typecheck.ExportSource, path, name string) types.Type {
	t.Helper()
	pkg, _ := probeCache(t, fset, cache, all, path)
	obj := pkg.Scope().Lookup(name)
	if obj == nil {
		t.Fatalf("%s.%s not found", path, name)
	}
	return obj.Type()
}

// signature returns the signature of the function path declares as name.
func signature(t *testing.T, fset *token.FileSet, cache *typecheck.Cache, all typecheck.ExportSource, path, name string) *types.Signature {
	t.Helper()
	sig, ok := declared(t, fset, cache, all, path, name).(*types.Signature)
	if !ok {
		t.Fatalf("%s.%s is not a function", path, name)
	}
	return sig
}

// wantIdentical fails the test unless x and y are one type.
func wantIdentical(t *testing.T, what string, x, y types.Type) {
	t.Helper()
	if !types.Identical(x, y) {
		t.Errorf("%s: %s and %s are no longer identical", what, x, y)
	}
}

// TestCache_Invalidate asserts that a changed path, what refers to it and its
// cached failure are dropped, that the rest stays, and that the Cache asked is
// left as it was.
func TestCache_Invalidate(t *testing.T) {
	const broken1, broken2 = "example.com/inv/broken1", "example.com/inv/broken2"
	all, fset := newLinkedExports(t), token.NewFileSet()
	// s and clock are in it only as what the others refer to.
	cache := decodeAll(t, fset, all, pathC, pathB, pathA)
	for _, path := range []string{broken1, broken2} {
		if _, err := typecheck.ReadExport([]byte("not export data"), fset, path, cache); err == nil {
			t.Fatalf("ReadExport(%s): want a decode error", path)
		}
	}
	bytes := cache.Bytes()

	tests := []struct {
		name          string
		changed       string
		dropped, kept []string
		failed        int
	}{
		{name: "with its referrers", changed: pathS, dropped: []string{pathA, pathB}, kept: []string{pathC}, failed: 2},
		{name: "nothing refers to it", changed: pathB, dropped: []string{pathB}, kept: []string{pathA, pathC}, failed: 2},
		{name: "failed to decode", changed: broken1, kept: []string{pathA, pathB, pathC}, failed: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			next := cache.Invalidate([]string{tt.changed})
			for _, path := range tt.dropped {
				if _, hit := probeCache(t, fset, next, all, path); hit {
					t.Errorf("%s was kept", path)
				}
			}
			for _, path := range tt.kept {
				if _, hit := probeCache(t, fset, next, all, path); !hit {
					t.Errorf("%s was dropped", path)
				}
			}
			if got := next.FailedLen(); got != tt.failed {
				t.Errorf("FailedLen() = %d, want %d", got, tt.failed)
			}
		})
	}

	for _, path := range []string{pathA, pathB, pathC} {
		if _, hit := probeCache(t, fset, cache, all, path); !hit {
			t.Errorf("Invalidate dropped %s from the Cache asked", path)
		}
	}
	if got := cache.FailedLen(); got != 2 {
		t.Errorf("FailedLen() of the Cache asked = %d, want 2", got)
	}
	if got := cache.Bytes(); got != bytes {
		t.Errorf("Bytes() of the Cache asked = %d, want %d", got, bytes)
	}
}

// TestCache_Invalidate_DropsReferrersOfDroppedEntries asserts that an entry
// naming a package dropped for referring to a changed one is dropped too, or
// that package would be decoded a second time beside the one it still names.
func TestCache_Invalidate_DropsReferrersOfDroppedEntries(t *testing.T) {
	all, fset := newLinkedExports(t), token.NewFileSet()
	cache := decodeAll(t, fset, all, pathB, pathA, pathS)

	next := cache.Invalidate([]string{pathS})

	got := signature(t, fset, next, all, pathB, "New").Results().At(0).Type()
	wantIdentical(t, "b.New's result and a.T", got, declared(t, fset, next, all, pathA, "T"))
}

// TestCache_Invalidate_DropsPlaceholderReferringToAChangedPackage asserts that
// a placeholder holding a declaration that refers to a changed package is
// dropped, along with every entry naming that placeholder.
func TestCache_Invalidate_DropsPlaceholderReferringToAChangedPackage(t *testing.T) {
	all, fset := newLinkedExports(t), token.NewFileSet()
	cache := decodeAll(t, fset, all, pathViaT, pathViaV)

	next := cache.Invalidate([]string{pathS})

	v := declared(t, fset, next, all, pathViaV, "Y")
	wantIdentical(t, "viav.Y and p.V", v, declared(t, fset, next, all, pathP, "V"))
	field, ok := declared(t, fset, next, all, pathP, "T").Underlying().(*types.Struct)
	if !ok {
		t.Fatal("p.T is not a struct")
	}
	wantIdentical(t, "p.T.F and s.U", field.Field(0).Type(), declared(t, fset, next, all, pathS, "U"))
}

// TestCache_Invalidate_KeepsPlaceholderReferringToNothingChanged asserts that
// a placeholder that a dropped and a surviving entry both name stays, so the
// survivor stays cached and agrees with the next decode of the dropped one.
func TestCache_Invalidate_KeepsPlaceholderReferringToNothingChanged(t *testing.T) {
	all, fset := newLinkedExports(t), token.NewFileSet()
	cache := decodeAll(t, fset, all, pathC, pathA)

	next := cache.Invalidate([]string{pathS})

	if _, hit := probeCache(t, fset, next, all, pathC); !hit {
		t.Error("c, which refers to nothing changed, was dropped")
	}
	got := signature(t, fset, next, all, pathC, "Now").Results().At(0).Type()
	wantIdentical(t, "c.Now's result and a.Use's parameter", got, signature(t, fset, next, all, pathA, "Use").Params().At(1).Type())
}

// TestImporter_With_RedecodesThroughPlaceholders asserts that replacing a
// package reaches what names it only through a placeholder's declarations.
func TestImporter_With_RedecodesThroughPlaceholders(t *testing.T) {
	all, fset := newLinkedExports(t), token.NewFileSet()
	cache := decodeAll(t, fset, all, pathViaT)
	replacement, _ := probeCache(t, fset, typecheck.NewCache(), all, pathS)

	pkg, err := typecheck.NewImporter(fset, all, nil, cache).With(replacement).Import(pathViaT)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}

	field, ok := pkg.Scope().Lookup("X").Type().Underlying().(*types.Struct)
	if !ok {
		t.Fatal("viat.X is not a struct")
	}
	wantIdentical(t, "viat.X.F and the replacement's U", field.Field(0).Type(), replacement.Scope().Lookup("U").Type())
}
