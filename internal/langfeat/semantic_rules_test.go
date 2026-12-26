package langfeat_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// renderTokens writes each token as "text kind modifiers".
func renderTokens(src string, toks []langfeat.Token) []string {
	out := make([]string, 0, len(toks))
	for _, tok := range toks {
		s := src[tok.Range.StartOffset:tok.Range.EndOffset] + " " + langfeat.TokenKindNames[tok.Kind]
		for i, name := range langfeat.TokenModifierNames {
			if tok.Modifiers&(1<<i) != 0 {
				s += " " + name
			}
		}
		out = append(out, s)
	}
	return out
}

// TestSemanticTokens_Rules pins gopls's classification of a declaration,
// listing every token it has.
func TestSemanticTokens_Rules(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "predeclared names and blanks",
			src:  "func f() (err error) {\n\t_ = nil\n\tvar ok bool = true\n\t_ = ok\n\treturn\n}\n",
			want: []string{
				"func keyword", "f function definition signature", "err variable definition interface",
				"error type defaultLibrary interface",
				"_ variable", "= operator", "nil variable readonly defaultLibrary",
				"var keyword", "ok variable definition bool", "bool type defaultLibrary bool",
				"true variable readonly defaultLibrary",
				"_ variable", "= operator", "ok variable bool",
				"return keyword",
			},
		},
		{
			name: "operators are those of an expression or statement",
			src:  "type a = int\n\nvar c, d = 'x', 1 + 2\n\nfunc g(m map[a]int) {\n\tfor k := range m {\n\t\tk++\n\t}\n}\n",
			want: []string{
				"type keyword", "a type definition number", "int type defaultLibrary number",
				"var keyword", "c variable definition static number", "d variable definition static number",
				"'x' number", "1 number", "+ operator", "2 number",
				"func keyword", "g function definition signature", "m parameter definition map",
				"map keyword", "a type number", "int type defaultLibrary number",
				"for keyword", "k variable definition number", "range keyword", "m parameter map",
				"k variable number", "++ operator",
			},
		},
		{
			name: "format directives",
			src:  "func h(format string, args ...any) {}\n\nfunc i() {\n\th(\"a%[1]*.2fb%%c%s\", 1, 2.0, \"\")\n}\n",
			want: []string{
				"func keyword", "h function definition signature", "format parameter definition string",
				"string type defaultLibrary string", "args parameter definition slice", "... operator",
				"any type defaultLibrary interface",
				"func keyword", "i function definition signature", "h function signature",
				"\"a string", "%[1]*.2f string format", "b%%c string", "%s string format", "\" string",
				"1 number", "2.0 number", "\"\" string",
			},
		},
		{
			name: "labels, type switches and shadowing",
			src:  "var x any\n\nfunc len() {\nl:\n\tswitch x := x.(type) {\n\tcase []*int:\n\t\t_ = x\n\t\tbreak l\n\t}\n}\n",
			want: []string{
				"var keyword", "x variable definition static interface", "any type defaultLibrary interface",
				"func keyword", "len function definition signature shadowing",
				"l label definition",
				"switch keyword", "x variable definition shadowing", ":= operator",
				"x variable static interface", "type keyword",
				"case keyword", "* operator", "int type defaultLibrary number",
				"_ variable", "= operator", "x variable slice",
				"break keyword", "l label",
			},
		},
		{
			name: "directives and doc links",
			src:  "//go:noinline now\n//go:generate x\n\n// U is like [T.M], [*T] and [fmt.Stringer], not [t] or [a]: http://x.\nfunc U() {}\n\ntype T struct{}\n\nfunc (T) M() {}\n",
			want: []string{
				"// comment", "go:noinline namespace", "now comment",
				"//go:generate x comment",
				"// U is like [ comment", "T type struct", ". comment", "M method signature",
				"], [* comment", "T type struct", "] and [ comment", "fmt namespace",
				". comment", "Stringer type interface", "], not [t] or [a]: http://x. comment",
				"func keyword", "U function definition signature",
				"type keyword", "T type definition struct", "struct keyword",
				"func keyword", "T type struct", "M method definition signature",
			},
		},
		{
			name: "import paths",
			src:  "import (\n\t\"unicode/utf8\"\n\t. \"strings\"\n\tbb \"bytes\"\n)\n\nvar _ bb.Buffer\n\nvar _ = ToUpper(bb.MinRead)\n\nvar _ = utf8.UTFMax\n",
			want: []string{
				"import keyword", "utf8 namespace", "bb namespace",
				"var keyword", "_ variable definition static struct", "bb namespace", "Buffer type struct",
				"var keyword", "_ variable definition static string", "ToUpper function signature", "bb namespace",
				"MinRead variable readonly number",
				"var keyword", "_ variable definition static number", "utf8 namespace", "UTFMax variable readonly number",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			head := "package semantic\n\n"
			if tt.name == "directives and doc links" {
				head += "import _ \"fmt\"\n\n"
			}
			if strings.Contains(tt.src, "[fmt.") {
				head = "package semantic\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n\n"
			}
			src := head + tt.src
			reader := overlay.New()
			cp, path := newCheckedPackageOverlay(t, reader, "semantic", "semantic.go", src)
			toks, err := langfeat.SemanticTokens(cp, path, []byte(src))
			if err != nil {
				t.Fatalf("SemanticTokens: %v", err)
			}
			got := renderTokens(src, slices.DeleteFunc(toks, func(tok langfeat.Token) bool {
				return tok.Range.StartOffset < len(head)
			}))
			if !slices.Equal(got, tt.want) {
				t.Errorf("tokens =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// TestSemanticTokens_ClientFilter leaves out the kinds and modifiers a
// client does not list, keeping the positions of the rest.
func TestSemanticTokens_ClientFilter(t *testing.T) {
	text := []byte("var v = 1")
	toks := []langfeat.Token{
		{Range: langfeat.Range{StartOffset: 0, EndOffset: 3}, Kind: langfeat.TokenKeyword},
		{Range: langfeat.Range{StartOffset: 4, EndOffset: 5}, Kind: langfeat.TokenVariable, Modifiers: langfeat.ModDefinition | langfeat.ModStatic},
		{Range: langfeat.Range{StartOffset: 8, EndOffset: 9}, Kind: langfeat.TokenNumber},
	}
	filter := langfeat.NewTokenFilter([]string{"variable", "number"}, []string{"static"})
	got := langfeat.Encode(text, toks, filter)
	want := []uint32{
		0, 4, 1, uint32(langfeat.TokenVariable), uint32(langfeat.ModStatic),
		0, 4, 1, uint32(langfeat.TokenNumber), 0,
	}
	if !slices.Equal(got, want) {
		t.Errorf("Encode = %v, want %v", got, want)
	}
}
