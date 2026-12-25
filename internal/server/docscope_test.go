package server

import (
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

type exportBlobs map[string][]byte

func (b exportBlobs) ExportData(pkgPath string) ([]byte, bool, error) {
	data, ok := b[pkgPath]
	return data, ok, nil
}

// A decoded package lists the packages it only refers to, holding no more of
// them than it referred to and still being filled by their own decode.
func TestDocScopeImported_ReferredToPackageIsLoaded(t *testing.T) {
	dep := types.NewPackage("example.com/dep", "dep")
	name := types.NewTypeName(token.NoPos, dep, "T", nil)
	named := types.NewNamed(name, types.NewStruct(nil, nil), nil)
	dep.Scope().Insert(name)
	dep.MarkComplete()

	user := types.NewPackage("example.com/user", "user")
	user.Scope().Insert(types.NewVar(token.NoPos, user, "V", named))
	user.SetImports([]*types.Package{dep})
	user.MarkComplete()

	blob, err := typecheck.WriteExport(user, token.NewFileSet())
	if err != nil {
		t.Fatalf("WriteExport: %v", err)
	}
	src := exportBlobs{user.Path(): blob}
	decoded, err := typecheck.NewImporter(token.NewFileSet(), nil, src, typecheck.NewCache()).Import(user.Path())
	if err != nil {
		t.Fatalf("Import: %v", err)
	}

	d := &docScope{pkg: decoded, load: func(string) *types.Package { return dep }}
	if got := d.imported(dep.Path()); got != dep {
		t.Errorf("imported(%q) = %p (complete %t), want the loaded package %p", dep.Path(), got, got.Complete(), dep)
	}
}
