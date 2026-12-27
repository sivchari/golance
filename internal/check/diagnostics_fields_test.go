package check

import (
	"errors"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// diagnose type-checks files, parsed as Engine parses them, and returns
// their diagnostics.
func diagnose(t *testing.T, files map[string]string) []Diag {
	t.Helper()
	fset := token.NewFileSet()
	var asts []*ast.File
	var parseErrs scanner.ErrorList
	reader := mapReader{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		reader[name] = []byte(files[name])
		f, err := parser.ParseFile(fset, name, files[name], parser.ParseComments|parser.AllErrors|parser.SkipObjectResolution)
		if list, ok := errors.AsType[scanner.ErrorList](err); ok {
			parseErrs = append(parseErrs, list...)
		}
		asts = append(asts, f)
	}
	parseErrs.Sort()
	imp, ok := importer.Default().(types.ImporterFrom)
	if !ok {
		t.Fatal("importer.Default is not a types.ImporterFrom")
	}
	pkg, info, typeErrs := typecheck.CheckPackage(fset, asts, "p", imp)
	return Diagnostics(&CheckedPackage{
		pkgPath:   "p",
		fset:      fset,
		files:     asts,
		pkg:       pkg,
		info:      info,
		parseErrs: parseErrs,
		typeErrs:  typeErrs,
		texts:     reader,
	}, reader)
}

// wantDiag is the part of a Diag that does not depend on a message's wording.
type wantDiag struct {
	source, code                         string
	startLine, startCol, endLine, endCol uint32
	unnecessary                          bool
}

func TestDiagnostics_Fields(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want wantDiag
	}{
		{
			name: "undeclared_name",
			src:  "package p\n\nvar _ = missing\n",
			want: wantDiag{source: SourceCompiler, code: "UndeclaredName", startLine: 2, startCol: 8, endLine: 2, endCol: 15},
		},
		{
			name: "unused_var",
			src:  "package p\n\nfunc F() {\n\tx := 1\n}\n",
			want: wantDiag{source: SourceCompiler, code: "UnusedVar", startLine: 3, startCol: 1, endLine: 3, endCol: 2, unnecessary: true},
		},
		{
			name: "unused_import",
			src:  "package p\n\nimport \"unsafe\"\n",
			want: wantDiag{source: SourceCompiler, code: "UnusedImport", startLine: 2, startCol: 7, endLine: 2, endCol: 15, unnecessary: true},
		},
		{
			name: "soft_error_no_new_var",
			src:  "package p\n\nfunc F() {\n\ta := 1\n\ta := 2\n\t_ = a\n}\n",
			want: wantDiag{source: SourceCompiler, code: "NoNewVar", startLine: 4, startCol: 1, endLine: 4, endCol: 7},
		},
		{
			// go/types reports only a position, the closing brace; the range
			// extends to the next delimiter as gopls's does.
			name: "zero_width_extends_to_delimiter",
			src:  "package p\n\nfunc F() int {\n}\n",
			want: wantDiag{source: SourceCompiler, code: "MissingReturn", startLine: 3, startCol: 0, endLine: 3, endCol: 1},
		},
		{
			// The position is itself a delimiter, so the range stays empty.
			name: "zero_width_stays_on_delimiter",
			src:  "package p\n\nfunc g(int) {}\n\nfunc F() {\n\tg()\n}\n",
			want: wantDiag{source: SourceCompiler, code: "WrongArgCount", startLine: 5, startCol: 3, endLine: 5, endCol: 3},
		},
		{
			name: "syntax_error_is_zero_width",
			src:  "package p\n\nfunc F() {\n\tvar x int ident\n}\n",
			want: wantDiag{source: SourceSyntax, startLine: 3, startCol: 11, endLine: 3, endCol: 11},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diags := diagnose(t, map[string]string{"a.go": tt.src})
			if len(diags) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %+v", len(diags), diags)
			}
			d := diags[0]
			got := wantDiag{
				source: d.Source, code: d.Code,
				startLine: d.StartLine, startCol: d.StartCol, endLine: d.EndLine, endCol: d.EndCol,
				unnecessary: d.Unnecessary,
			}
			if got != tt.want {
				t.Errorf("diagnostic = %+v, want %+v (%q)", got, tt.want, d.Message)
			}
			if d.Severity != SeverityError {
				t.Errorf("severity = %v, want SeverityError", d.Severity)
			}
		})
	}
}

// TestDiagnostics_OtherDeclaration covers go/types' secondary errors, which
// become related information and a diagnostic of their own at the other
// location, as in gopls.
func TestDiagnostics_OtherDeclaration(t *testing.T) {
	diags := diagnose(t, map[string]string{
		"a.go": "package p\n\nfunc F() {}\n",
		"b.go": "package p\n\nfunc F() {}\n",
	})
	if len(diags) != 2 {
		t.Fatalf("got %d diagnostics, want 2: %+v", len(diags), diags)
	}
	first := Related{File: "a.go", StartLine: 2, StartCol: 5, EndLine: 2, EndCol: 6, Message: "other declaration of F"}
	second := Related{File: "b.go", StartLine: 2, StartCol: 5, EndLine: 2, EndCol: 6}
	want := []struct {
		file, message string
		related       Related
	}{
		{"b.go", "F redeclared in this block", first},
		{"a.go", "F redeclared in this block (see details)", second},
	}
	for i, w := range want {
		d := diags[i]
		if d.File != w.file || d.Message != w.message || d.Code != "DuplicateDecl" {
			t.Errorf("diagnostic %d = %s %q (%s), want %s %q (DuplicateDecl)", i, d.File, d.Message, d.Code, w.file, w.message)
		}
		if !slices.Equal(d.Related, []Related{w.related}) {
			t.Errorf("diagnostic %d related = %+v, want %+v", i, d.Related, w.related)
		}
	}
}

// TestDiagnostics_ParseErrorHidesTheRestOfItsFile pins gopls's rule: only a
// file's first parse error is reported, and none of its type errors, while
// the package's other files keep theirs.
func TestDiagnostics_ParseErrorHidesTheRestOfItsFile(t *testing.T) {
	diags := diagnose(t, map[string]string{
		"a.go": "package p\n\nvar _ = missingInA\n\nfunc F( {\n\n}}}\n",
		"b.go": "package p\n\nvar _ = missingInB\n",
	})
	var got []string
	for _, d := range diags {
		got = append(got, filepath.Base(d.File)+" "+d.Source+" "+d.Code)
	}
	want := []string{"a.go syntax ", "b.go compiler UndeclaredName"}
	if !slices.Equal(got, want) {
		t.Errorf("diagnostics = %q, want %q (%+v)", got, want, diags)
	}
}

// TestErrorCode_ReadsGoTypesFields fails when go/types drops or renames the
// unexported fields the code and range of a diagnostic are read from.
func TestErrorCode_ReadsGoTypesFields(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "a.go", "package p\n\nvar _ = missing\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, typeErrs := typecheck.CheckPackage(fset, []*ast.File{f}, "p", nil)
	if len(typeErrs) != 1 {
		t.Fatalf("type errors = %v, want 1", typeErrs)
	}
	if got := errorCode(typeErrs[0]); got != "UndeclaredName" {
		t.Errorf("errorCode = %q, want UndeclaredName", got)
	}
	start, end, ok := typeErrorRange(fset, typeErrs[0])
	if !ok || end.Offset-start.Offset != len("missing") {
		t.Errorf("typeErrorRange = %v, %v, %v, want the span of the identifier", start, end, ok)
	}
}

// TestErrorCodeNames_MatchToolchain fails when the running toolchain's error
// codes differ from errorCodeNames, e.g. after a Go release adds one.
func TestErrorCodeNames_MatchToolchain(t *testing.T) {
	path := filepath.Join(build.Default.GOROOT, "src", "internal", "types", "errors", "codes.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	pkg, err := (&types.Config{}).Check("errors", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatalf("type-check %s: %v", path, err)
	}
	want := make(map[string]string) // by constant value
	for _, name := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(name).(*types.Const)
		if ok && c.Val().String()[0] != '-' && c.Val().String() != "0" {
			want[c.Val().String()] = name
		}
	}
	got := make(map[string]string)
	for i, name := range errorCodeNames {
		if name != "" {
			got[strconv.Itoa(i)] = name
		}
	}
	if !maps.Equal(got, want) {
		for k, v := range want {
			if got[k] != v {
				t.Errorf("code %s = %q, the toolchain names it %q", k, got[k], v)
			}
		}
		for k, v := range got {
			if _, ok := want[k]; !ok {
				t.Errorf("code %s = %q, which the toolchain does not define", k, v)
			}
		}
	}
}
