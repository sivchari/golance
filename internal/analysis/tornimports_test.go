package analysis

import (
	"go/token"
	"go/types"
	"testing"
)

type importFunc func(path string) (*types.Package, error)

func (f importFunc) Import(path string) (*types.Package, error) { return f(path) }

func (f importFunc) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return f(path)
}

// The workers share an importer, so the check of one can read an import list
// that the decode of another is setting. A nil entry stands in for that.
func TestFactBatchTypeCheck_TornImportList(t *testing.T) {
	t.Parallel()
	dep := types.NewPackage("example.com/dep", "dep")
	name := types.NewTypeName(token.NoPos, dep, "T", nil)
	named := types.NewNamed(name, types.NewStruct(nil, nil), nil)
	dep.Scope().Insert(name)
	dep.Scope().Insert(types.NewVar(token.NoPos, dep, "V", named))
	dep.MarkComplete()

	calls := 0
	imp := importFunc(func(string) (*types.Package, error) {
		calls++
		// Only the first check finds the list half written.
		if calls == 1 {
			dep.SetImports([]*types.Package{nil})
		} else {
			dep.SetImports(nil)
		}
		return dep, nil
	})
	d, err := NewDriver()
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	b := &factBatch{d: d, fset: token.NewFileSet(), imp: imp}

	// The type error names dep.T, which makes go/types walk the import lists.
	const src = "package p\n\nimport \"example.com/dep\"\n\nvar _ int = dep.V\n"
	pkg, imported := b.typeCheck("p", "/p", []string{"p.go"}, map[string][]byte{"/p/p.go": []byte(src)})

	if len(pkg.TypeErrors) != 1 || !imported {
		t.Errorf("errors = %v, imported = %v, want the one type error of a complete check", pkg.TypeErrors, imported)
	}
}
