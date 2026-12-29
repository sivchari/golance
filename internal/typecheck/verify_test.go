package typecheck_test

import (
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

func TestVerifyExport_ValidatesTheBlob(t *testing.T) {
	const depPath, userPath = "example.com/dep", "example.com/user"

	dep := types.NewPackage(depPath, "dep")
	name := types.NewTypeName(token.NoPos, dep, "T", nil)
	types.NewNamed(name, types.NewStruct(nil, nil), nil)
	dep.Scope().Insert(name)
	dep.MarkComplete()
	depBlob, err := typecheck.WriteExport(dep, token.NewFileSet())
	if err != nil {
		t.Fatalf("WriteExport dep: %v", err)
	}

	fset, cache := token.NewFileSet(), typecheck.NewCache()
	decoded, err := typecheck.ReadExport(depBlob, fset, depPath, cache)
	if err != nil {
		t.Fatalf("ReadExport dep: %v", err)
	}
	user := types.NewPackage(userPath, "user")
	user.Scope().Insert(types.NewVar(token.NoPos, user, "V", decoded.Scope().Lookup("T").Type()))
	user.SetImports([]*types.Package{decoded})
	user.MarkComplete()
	blob, err := typecheck.WriteExport(user, fset)
	if err != nil {
		t.Fatalf("WriteExport user: %v", err)
	}

	tests := []struct {
		name    string
		data    []byte
		wantErr bool
	}{
		{name: "intact", data: blob},
		{name: "truncated", data: blob[:len(blob)/2], wantErr: true},
		{name: "not export data", data: []byte("not export data"), wantErr: true},
	}
	var verifier typecheck.ExportVerifier
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifier.Verify(tt.data, userPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("VerifyExport() = %v, want an error: %t", err, tt.wantErr)
			}
		})
	}
}

func TestVerifyExport_DoesNotChangeIncompleteDependencies(t *testing.T) {
	src := token.NewFileSet()
	file := src.AddFile("dep.go", -1, 20)
	dep := types.NewPackage("example.com/dep", "dep")
	namedAt := func(name string, offset int) *types.Named {
		obj := types.NewTypeName(file.Pos(offset), dep, name, nil)
		named := types.NewNamed(obj, types.NewStruct(nil, nil), nil)
		dep.Scope().Insert(obj)
		return named
	}
	first, later := namedAt("First", 1), namedAt("Later", 2)
	dep.MarkComplete()

	encode := func(path string, named *types.Named) []byte {
		pkg := types.NewPackage(path, "user")
		pkg.Scope().Insert(types.NewVar(file.Pos(3), pkg, "V", named))
		pkg.SetImports([]*types.Package{dep})
		pkg.MarkComplete()
		data, err := typecheck.WriteExport(pkg, src)
		if err != nil {
			t.Fatalf("WriteExport(%s): %v", path, err)
		}
		return data
	}

	fset, cache := token.NewFileSet(), typecheck.NewCache()
	const earlierPath = "example.com/earlier"
	earlier, err := typecheck.ReadExport(encode(earlierPath, first), fset, earlierPath, cache)
	if err != nil {
		t.Fatalf("ReadExport(%s): %v", earlierPath, err)
	}
	placeholder := earlier.Imports()[0]
	if placeholder.Complete() || placeholder.Scope().Lookup("Later") != nil {
		t.Fatal("expected an incomplete dependency without Later")
	}

	base := fset.Base()
	const laterPath = "example.com/later"
	var verifier typecheck.ExportVerifier
	if err := verifier.Verify(encode(laterPath, later), laterPath); err != nil {
		t.Fatalf("VerifyExport(%s): %v", laterPath, err)
	}
	if placeholder.Scope().Lookup("Later") != nil {
		t.Error("verification added Later to the cache's dependency")
	}
	if fset.Base() != base {
		t.Error("verification added files to the cache's file set")
	}
}
