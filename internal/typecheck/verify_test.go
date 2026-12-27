package typecheck_test

import (
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// VerifyExport tells whether a blob decodes among the packages it was written
// against, without adding its package to them.
func TestVerifyExport_AgainstTheCachesPackages(t *testing.T) {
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
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := typecheck.VerifyExport(tt.data, fset, userPath, cache)
			if (err != nil) != tt.wantErr {
				t.Errorf("VerifyExport() = %v, want an error: %t", err, tt.wantErr)
			}
			if _, ok := cache.Lookup(userPath); ok {
				t.Error("VerifyExport() added the package to the cache")
			}
		})
	}
}
