package check

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"testing"
)

func TestRepairSelectors_KeepsTheDeclarationsAfter(t *testing.T) {
	const after = "\n\nfunc B() int { return 2 }\n"
	tests := []struct {
		name, src, want string
	}{
		{"before a keyword", "func A() {\n\ts.\n\tif true {\n\t}\n}", "func A() {\n\ts._\n\tif true {\n\t}\n}"},
		{"adjacent keyword", "func A() {\n\ts.return\n}", "func A() {\n\ts._;return\n}"},
		{"keyword on the line", "func A() {\n\ts. return\n}", "func A() {\n\ts._; return\n}"},
		{"before the next declaration", "var v = x.", "var v = x._"},
		{"field type", "type S struct {\n\tf x.\n}", "type S struct {\n\tf x._\n}"},
		{"parameter type", "func A(v x.) {}", "func A(v x._) {}"},
		{"call argument", "func A() { println(s.) }", "func A() { println(s._) }"},
		{"composite key", "var v = map[int]int{x.: 1}", "var v = map[int]int{x._: 1}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := string(RepairSelectors([]byte("package p\n\n" + tt.src + after)))
			if want := "package p\n\n" + tt.want + after; got != want {
				t.Fatalf("RepairSelectors = %q, want %q", got, want)
			}
			f, _ := parser.ParseFile(token.NewFileSet(), "p.go", got, parser.SkipObjectResolution)
			declaresB := func(d ast.Decl) bool {
				fn, ok := d.(*ast.FuncDecl)
				return ok && fn.Name.Name == "B"
			}
			if f == nil || !slices.ContainsFunc(f.Decls, declaresB) {
				t.Errorf("B is lost from %q", got)
			}
		})
	}
}

func TestRepairSelectors_LeavesValidGoAlone(t *testing.T) {
	const src = `package p

import . "fmt"

func A(v any, x struct{ y []int }) {
	_ = v.(int)
	switch v.(type) {
	}
	Println(x.
		y, .5, []any{x.y}...)
}
`
	if got := string(RepairSelectors([]byte(src))); got != src {
		t.Errorf("RepairSelectors = %q, want the source unchanged", got)
	}
}

// The columns are those gopls v0.24.0 reports for these files.
func TestDiagnostics_SyntaxErrorAfterAnUnfinishedSelector(t *testing.T) {
	const head, after = "package p\n\n", "\n\nfunc B() int { return 2 }\n"
	tests := []struct {
		name, src string
		line, col uint32 // zero-based
	}{
		{"keyword on the next line", "func A() {\n\tvar s struct{}\n\ts.\n\tif true {\n\t}\n}", 5, 0},
		{"brace on the next line", "type S struct {\n\tf x.\n}", 3, 6},
		{"next declaration", "var v = x.", 3, 0},
		{"same line", "func A(v x.) {}", 2, 11},
		{"no selector", "func A(v int) {\n\tx := \n}", 4, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := []byte(head + tt.src + after)
			_, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.AllErrors)
			var list scanner.ErrorList
			if !errors.As(err, &list) {
				t.Fatalf("ParseFile: %v", err)
			}

			d, ok := syntaxDiag(content(src), list[0])
			if !ok || d.StartLine != tt.line || d.StartCol != tt.col {
				t.Errorf("%s at %d:%d, want %d:%d", d.Message, d.StartLine, d.StartCol, tt.line, tt.col)
			}
		})
	}
}
