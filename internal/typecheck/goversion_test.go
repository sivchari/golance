package typecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestRecordGoVersion_LeavesPackageAsChecked(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	// Generic functions need go1.18: enforcing the recorded version would
	// reject this file.
	f, err := parser.ParseFile(fset, "p.go", "package p\n\ntype T struct{}\n\nfunc F[E any](e E) E { return e }\n", parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	pkg, _, typeErrs := CheckPackage(fset, []*ast.File{f}, "example.com/p", NewImporter(fset, nil, nil, NewCache()))
	if len(typeErrs) > 0 {
		t.Fatalf("type errors: %v", typeErrs)
	}

	RecordGoVersion(pkg, "go1.17")

	if got := pkg.GoVersion(); got != "go1.17" {
		t.Errorf("GoVersion() = %q, want go1.17", got)
	}
	if pkg.Name() != "p" || !pkg.Complete() || pkg.Scope().Lookup("F") == nil {
		t.Errorf("package = %v, complete %v, want it unchanged", pkg, pkg.Complete())
	}
}
