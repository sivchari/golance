package typecheck_test

import (
	"fmt"
	"go/token"
	"go/types"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// A Cache derived from another shares its packages, so decodes against the two
// write into the same package scopes and must take turns. Under the race
// detector, this fails when they do not.
func TestCache_DerivedCacheTakesTurnsWithItsParent(t *testing.T) {
	const perSide = 100

	shared := types.NewPackage("example.com/shared", "shared")
	decls := make([]types.Type, 0, 2*perSide+1)
	for i := range 2*perSide + 1 {
		name := types.NewTypeName(token.NoPos, shared, fmt.Sprintf("T%d", i), nil)
		decls = append(decls, types.NewNamed(name, types.NewStruct(nil, nil), nil))
		shared.Scope().Insert(name)
	}
	shared.MarkComplete()

	// referrer returns the export data of a package with a variable of each
	// of the types.
	referrer := func(path string, of []types.Type) []byte {
		pkg := types.NewPackage(path, "p")
		for i, typ := range of {
			pkg.Scope().Insert(types.NewVar(token.NoPos, pkg, fmt.Sprintf("V%d", i), typ))
		}
		pkg.SetImports([]*types.Package{shared})
		pkg.MarkComplete()
		blob, err := typecheck.WriteExport(pkg, token.NewFileSet())
		if err != nil {
			t.Fatalf("WriteExport %s: %v", path, err)
		}
		return blob
	}
	first := referrer("example.com/first", decls[:1])
	left := referrer("example.com/left", decls[1:perSide+1])
	right := referrer("example.com/right", decls[perSide+1:])

	tests := []struct {
		name   string
		derive func(fset *token.FileSet, cache *typecheck.Cache) *typecheck.Importer
	}{
		{
			name: "invalidated",
			derive: func(fset *token.FileSet, cache *typecheck.Cache) *typecheck.Importer {
				return typecheck.NewImporter(fset, nil, nil, cache.Invalidate([]string{"example.com/unrelated"}))
			},
		},
		{
			name: "rebased",
			derive: func(fset *token.FileSet, cache *typecheck.Cache) *typecheck.Importer {
				other := types.NewPackage("example.com/other", "other")
				other.MarkComplete()
				imp, ok := typecheck.NewImporter(fset, nil, nil, cache).With(other).(*typecheck.Importer)
				if !ok {
					t.Fatal("With did not return an *Importer")
				}
				return imp
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range 20 {
				fset := token.NewFileSet()
				cache := typecheck.NewCache()
				parent := typecheck.NewImporter(fset, nil, nil, cache)
				// Leaves shared as an incomplete package both caches hold.
				if _, err := parent.Read(first, "example.com/first"); err != nil {
					t.Fatalf("Read first: %v", err)
				}
				derived := tt.derive(fset, cache)

				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, decode := range []struct {
					imp  *typecheck.Importer
					blob []byte
					path string
				}{{parent, left, "example.com/left"}, {derived, right, "example.com/right"}} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						if _, err := decode.imp.Read(decode.blob, decode.path); err != nil {
							t.Errorf("Read %s: %v", decode.path, err)
						}
					}()
				}
				close(start)
				wg.Wait()
			}
		})
	}
}
