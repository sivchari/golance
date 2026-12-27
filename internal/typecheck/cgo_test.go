package typecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

// TestCheckPackage_CgoFollowUpsByNameForm pins that the type an error names
// is found however go/types prints it.
func TestCheckPackage_CgoFollowUpsByNameForm(t *testing.T) {
	deps := sourceImporter{}
	deps.add(t, "example.com/a/lib", "package lib\n\nimport \"C\"\n\ntype Code C.int\n")
	deps.add(t, "example.com/b/lib", "package lib\n\ntype Code int\n")
	deps.add(t, "example.com/mid", "package mid\n\nimport \"example.com/a/lib\"\n\nfunc Get() lib.Code { panic(0) }\n")

	// Each source is checked alone: go/types reports an error about an
	// invalid type only when it is the first one.
	tests := []struct {
		name string
		src  string
		kept []string // the type named by each error that must survive
	}{
		{
			name: "converted from, the only use",
			src:  "package p\n\nimport \"C\"\n\ntype code C.int\n\nfunc f(c code) int { return int(c) }\n",
		},
		{
			name: "from an indirect import",
			src:  "package p\n\nimport \"example.com/mid\"\n\nvar _ string = mid.Get()\n",
		},
		{
			name: "qualified by path when two packages share a name",
			src: "package p\n\nimport (\n\ta \"example.com/a/lib\"\n\tb \"example.com/b/lib\"\n)\n\n" +
				"func f(x a.Code, y b.Code) {\n\tvar _ string = x\n\tvar _ string = y\n}\n",
			kept: []string{`"example.com/b/lib".Code`},
		},
		{
			name: "declared inside a function",
			src:  "package p\n\nimport \"C\"\n\nfunc f() {\n\ttype local C.int\n\tvar c local\n\tvar _ string = c\n}\n",
		},
		{
			name: "shadowed by a variable of the same name",
			src:  "package p\n\nimport \"C\"\n\ntype code C.int\n\nfunc f(code code) {\n\tvar _ string = code\n}\n",
		},
		{
			name: "an ordinary type beside an opaque one",
			src:  "package p\n\nimport \"C\"\n\ntype code C.int\n\ntype plain int\n\nfunc f(c code, p plain) {\n\tvar _ string = c\n\tvar _ string = p\n}\n",
			kept: []string{"type plain"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "p.go", tt.src, 0)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			_, _, errs := CheckPackage(fset, []*ast.File{f}, "example.com/p", deps)
			if len(errs) != len(tt.kept) {
				t.Fatalf("errors = %v, want %d", errs, len(tt.kept))
			}
			for i, want := range tt.kept {
				if !strings.Contains(errs[i].Msg, want) {
					t.Errorf("error %d = %q, want it to name %s", i, errs[i].Msg, want)
				}
			}
		})
	}
}

// sourceImporter imports packages checked from source.
type sourceImporter map[string]*types.Package

func (m sourceImporter) add(t *testing.T, path, src string) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path+".go", src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	pkg, _, errs := CheckPackage(fset, []*ast.File{f}, path, m)
	if len(errs) != 0 {
		t.Fatalf("check %s: %v", path, errs)
	}
	m[path] = pkg
}

func (m sourceImporter) Import(path string) (*types.Package, error) {
	return m.ImportFrom(path, "", 0)
}

func (m sourceImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	pkg, ok := m[path]
	if !ok {
		return nil, fmt.Errorf("unknown package %s", path)
	}
	return pkg, nil
}

func TestOfUntyped_Messages(t *testing.T) {
	for _, tt := range []struct {
		message string
		want    bool
	}{
		{message: "cannot convert C.struct_x{} (value with invalid type) to type T", want: true},
		{message: "cannot use p (variable of type *invalid type) as *int value in argument to f", want: true},
		{message: "invalid operation: p == q (mismatched types *invalid type and *int)", want: true},
		{message: "cannot use f() (value of type invalid type) as T value in variable declaration", want: true},
		{message: `cannot use "invalid type" (untyped string constant) as int value in assignment`},
		{message: "invalid recursive type T"},
		{message: "invalid operation: x + y (mismatched types int and string)"},
		{message: "undefined: x"},
	} {
		if got := OfUntyped(tt.message); got != tt.want {
			t.Errorf("OfUntyped(%q) = %t, want %t", tt.message, got, tt.want)
		}
	}
}
