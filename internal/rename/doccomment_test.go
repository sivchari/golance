package rename

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

func TestDocMentions_LineDirective(t *testing.T) {
	// A //line directive, as generated files have, moves what go/token calls
	// a line away from the lines of the file.
	const src = "package p\n\n//line gen.y:900\n\n/* Value is what\nValue returns. */\nvar Value int\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var id *ast.Ident
	ast.Inspect(f, func(n ast.Node) bool {
		if spec, ok := n.(*ast.ValueSpec); ok {
			id = spec.Names[0]
		}
		return true
	})
	if id == nil {
		t.Fatal("no declaration parsed")
	}
	var got []int
	for _, pos := range docMentions(fset, f, id) {
		got = append(got, fset.File(pos).Offset(pos))
	}
	first := strings.Index(src, "Value is")
	second := strings.Index(src, "Value returns")
	if want := []int{first, second}; !slices.Equal(got, want) {
		t.Errorf("docMentions = %v, want %v", got, want)
	}
}
