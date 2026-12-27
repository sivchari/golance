package langfeat_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

// TestDocumentSymbols_Shapes pins gopls's outline, a symbol a line:
// "name Kind detail | range | selection", children indented.
func TestDocumentSymbols_Shapes(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "methods are listed with their receiver, in source order",
			src:  "func (p *T[K]) M(a int) error { return nil }\n\ntype T[K any] struct{}\n\nfunc _() {}\n",
			want: []string{
				"(*T[K]).M Method func(a int) error | func (p *T[K]) M(a int) error { return nil } | M",
				"T Struct struct{} | T[K any] struct{} | T",
			},
		},
		{
			name: "a constructor stays beside its type",
			src:  "type W struct{}\n\nfunc NewW() *W { return nil }\n",
			want: []string{
				"W Struct struct{} | W struct{} | W",
				"NewW Function func() *W | func NewW() *W { return nil } | NewW",
			},
		},
		{
			name: "a type's range is its spec, a field's its whole line",
			src:  "type (\n\tS struct {\n\t\ta, b int `j`\n\t\t*io.Reader\n\t}\n\tF func(int)\n)\n",
			want: []string{
				"S Struct struct{...} | S struct {\n\t\ta, b int `j`\n\t\t*io.Reader\n\t} | S",
				"  a Field int | a, b int `j` | a",
				"  b Field int | a, b int `j` | b",
				"  Reader Field *io.Reader | *io.Reader | Reader",
				"F Class func(int) | F func(int) | F",
			},
		},
		{
			name: "interface members",
			src:  "type I interface {\n\tM()\n\t~int | ~string\n}\n",
			want: []string{
				"I Interface interface{...} | I interface {\n\tM()\n\t~int | ~string\n} | I",
				"  M Method func() | M() | M",
				"  ~int | ~string Field  | ~int | ~string | ~int | ~string",
			},
		},
		{
			name: "values",
			src:  "var x, _ = 1, 2\n\nconst c int = 1\n",
			want: []string{
				"x Variable  | x, _ = 1, 2 | x",
				"c Constant int | c int = 1 | c",
			},
		},
	}
	kinds := map[langfeat.SymbolKind]string{
		langfeat.SymbolFunc: "Function", langfeat.SymbolMethod: "Method", langfeat.SymbolType: "Struct",
		langfeat.SymbolInterface: "Interface", langfeat.SymbolVar: "Variable", langfeat.SymbolConst: "Constant",
		langfeat.SymbolField: "Field", langfeat.SymbolClass: "Class",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package p\n\n" + tt.src
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "/p/a.go", src, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			cp := check.FromSource("", "/p", fset, []*ast.File{f}, nil, nil, map[string][]byte{"/p/a.go": []byte(src)})
			syms, err := langfeat.DocumentSymbols(cp, "/p/a.go")
			if err != nil {
				t.Fatalf("DocumentSymbols: %v", err)
			}
			var got []string
			var walk func(indent string, syms []langfeat.Symbol)
			walk = func(indent string, syms []langfeat.Symbol) {
				for _, s := range syms {
					got = append(got, fmt.Sprintf("%s%s %s %s | %s | %s", indent, s.Name, kinds[s.Kind], s.Detail,
						src[s.Range.StartOffset:s.Range.EndOffset], src[s.Selection.StartOffset:s.Selection.EndOffset]))
					walk(indent+"  ", s.Children)
				}
			}
			walk("", syms)
			if !slices.Equal(got, tt.want) {
				t.Errorf("DocumentSymbols =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}
