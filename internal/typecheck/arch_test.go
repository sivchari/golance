package typecheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

func TestCheckPackage_SizesFollowTheArch(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "a.go", "package a\n\nconst Big int = 1 << 40\n", 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	imp := typecheck.NewImporter(fset, nil, nil, typecheck.NewCache())

	for goarch, errors := range map[string]int{"386": 1, "arm": 1, "amd64": 0, "": 0, "unknown": 0} {
		_, _, errs := typecheck.CheckPackage(fset, []*ast.File{f}, "example.com/a", imp, typecheck.WithArch(goarch))
		if len(errs) != errors {
			t.Errorf("WithArch(%q): errors = %v, want %d", goarch, errs, errors)
		}
	}
}
