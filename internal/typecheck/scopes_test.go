package typecheck_test

import (
	"go/token"
	"go/types"
	"sync"
	"testing"

	"golang.org/x/tools/go/types/objectpath"

	"github.com/sivchari/golance/internal/typecheck"
)

// An object's package may be one that a decode has only declared part of, and
// that another decode is filling while the object's path is computed. Under the
// race detector, this fails when the two do not take turns.
func TestObjectPath_WhileItsPackageIsDecoded(t *testing.T) {
	const depPath, userPath = "example.com/dep", "example.com/user"

	dep := types.NewPackage(depPath, "dep")
	name := types.NewTypeName(token.NoPos, dep, "T", nil)
	named := types.NewNamed(name, types.NewStruct(nil, nil), nil)
	recv := types.NewVar(token.NoPos, dep, "t", named)
	named.AddMethod(types.NewFunc(token.NoPos, dep, "M", types.NewSignatureType(recv, nil, nil, nil, nil, false)))
	dep.Scope().Insert(name)
	// Objects only dep's own export data declares.
	for _, v := range []string{"A", "B", "C", "D", "E", "F", "G", "H"} {
		dep.Scope().Insert(types.NewVar(token.NoPos, dep, v, types.Typ[types.Int]))
	}
	dep.MarkComplete()

	user := types.NewPackage(userPath, "user")
	user.Scope().Insert(types.NewVar(token.NoPos, user, "V", named))
	user.SetImports([]*types.Package{dep})
	user.MarkComplete()

	src := blobSource{blobs: map[string][]byte{}}
	for _, pkg := range []*types.Package{dep, user} {
		blob, err := typecheck.WriteExport(pkg, token.NewFileSet())
		if err != nil {
			t.Fatalf("WriteExport %s: %v", pkg.Path(), err)
		}
		src.blobs[pkg.Path()] = blob
	}

	tests := []struct {
		name   string
		decode func(fset *token.FileSet, cache *typecheck.Cache) error
		path   func(obj types.Object) (objectpath.Path, error)
	}{
		{
			name: "import",
			decode: func(fset *token.FileSet, cache *typecheck.Cache) error {
				_, err := typecheck.NewImporter(fset, nil, src, cache).Import(depPath)
				return err
			},
			path: typecheck.ObjectPath,
		},
		{
			name: "read export",
			decode: func(fset *token.FileSet, cache *typecheck.Cache) error {
				_, err := typecheck.ReadExport(src.blobs[depPath], fset, depPath, cache)
				return err
			},
			path: func(obj types.Object) (objectpath.Path, error) {
				return typecheck.EncodeObjectPath(new(objectpath.Encoder), obj)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range 50 {
				fset, cache := token.NewFileSet(), typecheck.NewCache()
				method := methodThrough(t, typecheck.NewImporter(fset, nil, src, cache), userPath)
				atOnce(func() {
					for range 20 {
						if got, err := tt.path(method); err != nil || got == "" {
							t.Errorf("path of M = %q, %v", got, err)
						}
					}
				}, func() {
					if err := tt.decode(fset, cache); err != nil {
						t.Errorf("decode: %v", err)
					}
				})
			}
		})
	}
}

// methodThrough returns the method of the type that userPath's V has, without
// importing the package that declares it.
func methodThrough(t *testing.T, imp *typecheck.Importer, userPath string) *types.Func {
	t.Helper()
	user, err := imp.Import(userPath)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	v := user.Scope().Lookup("V")
	typ, ok := v.Type().(*types.Named)
	if !ok {
		t.Fatalf("V has type %v, want a named type", v.Type())
	}
	return typ.Method(0)
}

// atOnce runs the functions on goroutines released together.
func atOnce(funcs ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, f := range funcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f()
		}()
	}
	close(start)
	wg.Wait()
}
