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

// The doc comment of an object reached through other packages' types resolves
// against a package only referred to, which the next decode that refers to
// more of it writes into.
func TestDocScope_ReferredToPackageBesideADecode(t *testing.T) {
	dep := types.NewPackage("example.com/dep", "dep")
	newType := func(name string) *types.Named {
		obj := types.NewTypeName(token.NoPos, dep, name, nil)
		dep.Scope().Insert(obj)
		return types.NewNamed(obj, types.NewStruct(nil, nil), nil)
	}
	first, second := newType("First"), newType("Second")
	dep.MarkComplete()

	src := exportBlobs{}
	for path, typ := range map[string]*types.Named{"example.com/first": first, "example.com/second": second} {
		user := types.NewPackage(path, "user")
		user.Scope().Insert(types.NewVar(token.NoPos, user, "V", typ))
		user.SetImports([]*types.Package{dep})
		user.MarkComplete()
		blob, err := typecheck.WriteExport(user, token.NewFileSet())
		if err != nil {
			t.Fatalf("WriteExport: %v", err)
		}
		src[path] = blob
	}
	importer := typecheck.NewImporter(token.NewFileSet(), nil, src, typecheck.NewCache())
	decoded, err := importer.Import("example.com/first")
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	referred := decoded.Imports()[0]

	done := make(chan error, 1)
	go func() {
		_, err := importer.Import("example.com/second")
		done <- err
	}()
	d := &docScope{pkg: referred, locate: func(types.Object) (token.Position, bool) { return token.Position{}, true }}
	if !d.lookupSym("", "First") {
		t.Error("First is not found")
	}
	if _, ok := d.resolveName("First"); !ok {
		t.Error("First does not resolve")
	}
	d.lookupPackage("strings")
	if err := <-done; err != nil {
		t.Fatalf("Import: %v", err)
	}
}
