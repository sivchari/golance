package typecheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

type importFunc func(path string) (*types.Package, error)

func (f importFunc) Import(path string) (*types.Package, error) { return f(path) }

func (f importFunc) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return f(path)
}

// An import list that a decode sets while go/types follows it can be read with
// entries that are not there yet. A nil entry stands in for that here.
func TestCheckPackage_TornImportList(t *testing.T) {
	const depPath = "example.com/dep"
	const src = `package p

import "example.com/dep"

var _ int = dep.V
`
	dep := types.NewPackage(depPath, "dep")
	name := types.NewTypeName(token.NoPos, dep, "T", nil)
	named := types.NewNamed(name, types.NewStruct(nil, nil), nil)
	dep.Scope().Insert(name)
	dep.Scope().Insert(types.NewVar(token.NoPos, dep, "V", named))
	dep.MarkComplete()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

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

	pkg, info, errs := typecheck.CheckPackage(fset, []*ast.File{file}, "p", imp)
	if calls != 2 {
		t.Errorf("the import was resolved %d times, want 2", calls)
	}
	if len(errs) != 1 {
		t.Errorf("errors = %v, want the one of the retried check alone", errs)
	}
	if pkg == nil || len(info.Uses) == 0 {
		t.Errorf("CheckPackage() = %v with %d uses, want a checked package", pkg, len(info.Uses))
	}
}

func TestRetryTornImports_OtherPanicsGoOn(t *testing.T) {
	calls := 0
	defer func() {
		if r := recover(); r != "unrelated" {
			t.Errorf("recovered %v, want the panic of check", r)
		}
		if calls != 1 {
			t.Errorf("check ran %d times, want once", calls)
		}
	}()
	typecheck.RetryTornImports(func() {
		calls++
		panic("unrelated")
	})
}
