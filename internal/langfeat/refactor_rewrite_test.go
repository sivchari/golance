package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

func TestRefactorings_ChangeQuote(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "to raw", run: true,
			kind: langfeat.KindChangeQuote, title: "Convert to raw string literal",
			files:    program("func main() {\n\tfmt.Println(\"a\\tb‸\\n\")\n}\n"),
			contains: map[string][]string{"p/p.go": {"fmt.Println(`a\tb\n`)"}},
		},
		{
			name: "to interpreted", run: true,
			kind: langfeat.KindChangeQuote, title: "Convert to interpreted string literal",
			files:    program("func main() {\n\tfmt.Println(`a \"q\"‸ \\d`)\n}\n"),
			contains: map[string][]string{"p/p.go": {`fmt.Println("a \"q\" \\d")`}},
		},
		{
			name: "backquote cannot be raw",
			kind: langfeat.KindChangeQuote, absent: true,
			files: one("package p\n\nvar s = \"a`‸b\"\n"),
		},
		{
			name: "import path",
			kind: langfeat.KindChangeQuote, absent: true,
			files: one("package p\n\nimport _ \"o‸s\"\n"),
		},
	})
}

func TestRefactorings_InvertIf(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "swaps the branches", run: true,
			kind: langfeat.KindInvertIf, title: "Invert 'if' condition",
			files:    program("func f(a, b int) {\n\tif‸ a == b {\n\t\tfmt.Println(\"same\")\n\t} else {\n\t\tfmt.Println(\"differ\")\n\t}\n}\n\nfunc main() {\n\tf(1, 1)\n\tf(1, 2)\n}\n"),
			contains: map[string][]string{"p/p.go": {"if a != b {\n\t\tfmt.Println(\"differ\")\n\t} else {\n\t\tfmt.Println(\"same\")\n\t}"}},
		},
		{
			name: "de morgan keeps precedence", run: true,
			kind:     langfeat.KindInvertIf,
			files:    program("func f(a, b, c bool) {\n\tif‸ a && b || !c {\n\t\tfmt.Println(1)\n\t} else {\n\t\tfmt.Println(2)\n\t}\n}\n\nfunc main() {\n\tfor i := range 8 {\n\t\tf(i&1 != 0, i&2 != 0, i&4 != 0)\n\t}\n}\n"),
			contains: map[string][]string{"p/p.go": {"if (!a || !b) && c {"}},
		},
		{
			name: "floats are not flipped", run: true,
			kind:     langfeat.KindInvertIf,
			files:    program("func f(x float64) {\n\tif‸ x < 1 {\n\t\tfmt.Println(\"lt\")\n\t} else {\n\t\tfmt.Println(\"other\")\n\t}\n}\n\nfunc main() {\n\tzero := 0.0\n\tf(zero / zero)\n\tf(0)\n}\n"),
			contains: map[string][]string{"p/p.go": {"if !(x < 1) {"}},
		},
		{
			name: "unindents after a returning else", run: true,
			kind:     langfeat.KindInvertIf,
			files:    program("func f(ok bool) int {\n\tif‸ ok {\n\t\tfmt.Println(\"long\")\n\t\tfmt.Println(\"path\")\n\t} else {\n\t\treturn 0\n\t}\n\treturn 1\n}\n\nfunc main() {\n\tfmt.Println(f(true), f(false))\n}\n"),
			contains: map[string][]string{"p/p.go": {"if !ok {\n\t\treturn 0\n\t}\n\n\tfmt.Println(\"long\")\n\tfmt.Println(\"path\")\n\treturn 1"}},
		},
		{
			name: "no else",
			kind: langfeat.KindInvertIf, absent: true,
			files: one("package p\n\nfunc f(ok bool) {\n\tif‸ ok {\n\t}\n}\n"),
		},
	})
}

func TestRefactorings_SplitJoinLines(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "split arguments", run: true,
			kind: langfeat.KindSplitLines, title: "Split arguments into separate lines",
			files:    program("func main() {\n\tfmt.Println(1, ‸2, 3)\n}\n"),
			contains: map[string][]string{"p/p.go": {"fmt.Println(\n\t\t1,\n\t\t2,\n\t\t3,\n\t)"}},
		},
		{
			name: "join elements", run: true,
			kind: langfeat.KindJoinLines, title: "Join elements into one line",
			files:    program("func main() {\n\tfmt.Println([]int{\n\t\t1,‸\n\t\t2,\n\t})\n}\n"),
			contains: map[string][]string{"p/p.go": {"[]int{1, 2}"}},
		},
		{
			name: "split parameters and keep the ellipsis",
			kind: langfeat.KindSplitLines, title: "Split arguments into separate lines",
			files:    one("package p\n\nfunc g(int, ...int) {}\n\nfunc f(xs []int) {\n\tg(1, ‸xs...)\n}\n"),
			contains: map[string][]string{"p/p.go": {"g(\n\t\t1,\n\t\txs...,\n\t)"}},
		},
		{
			name: "split results",
			kind: langfeat.KindSplitLines, title: "Split results into separate lines",
			files:    one("package p\n\nfunc f() (a int, ‸b string) {\n\treturn\n}\n"),
			contains: map[string][]string{"p/p.go": {"func f() (\n\ta int,\n\tb string,\n) {"}},
		},
		{
			name: "line comment blocks joining",
			kind: langfeat.KindJoinLines, absent: true,
			files: one("package p\n\nvar v = []int{\n\t1, // one\n\t2,‸\n}\n"),
		},
		{
			name: "single item",
			kind: langfeat.KindSplitLines, absent: true,
			files: one("package p\n\nvar v = []int{1‸}\n"),
		},
	})
}

func TestRefactorings_EliminateDotImport(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "qualifies uses", run: true,
			kind: langfeat.KindEliminateDotImport, title: "Eliminate dot import",
			files:    map[string]string{"p/p.go": "package main\n\nimport (\n\t\"fmt\"\n\t. ‸\"strings\"\n)\n\nfunc main() {\n\tvar b Builder\n\tb.WriteString(ToUpper(\"a\"))\n\tfmt.Println(b.String(), Repeat(\"x\", 2))\n}\n"},
			contains: map[string][]string{"p/p.go": {"\t\"strings\"\n", "var b strings.Builder", "b.WriteString(strings.ToUpper(\"a\"))", "strings.Repeat"}},
		},
		{
			name: "shadowed name",
			kind: langfeat.KindEliminateDotImport, absent: true,
			files: one("package p\n\nimport . ‸\"strings\"\n\nfunc f(strings string) string {\n\treturn ToUpper(strings)\n}\n"),
		},
	})
}

func TestRefactorings_StructTags(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "add to exported fields",
			kind: langfeat.KindAddTags, title: "Add struct tags",
			files:    one("package p\n\ntype T struct‸ {\n\tUserID   int\n\tHTTPPath string `yaml:\"p\"`\n\tsecret   int\n}\n"),
			contains: map[string][]string{"p/p.go": {"`json:\"user_id\"`", "`yaml:\"p\" json:\"http_path\"`", "secret   int\n"}},
		},
		{
			name: "remove",
			kind: langfeat.KindRemoveTags, title: "Remove struct tags",
			files: one("package p\n\ntype T struct‸ {\n\tA int `json:\"a\"`\n\tB int `json:\"b\"`\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\ntype T struct {\n\tA int\n\tB int\n}\n"},
		},
		{
			name: "add to a struct with only unexported fields",
			kind: langfeat.KindAddTags, title: "Add struct tags",
			files:    one("package p\n\nfunc f() {\n\ttests := []struct‸ {\n\t\tname    string\n\t\twantErr bool\n\t}{}\n\t_ = tests\n}\n"),
			contains: map[string][]string{"p/p.go": {"`json:\"name\"`", "`json:\"want_err\"`"}},
		},
		{
			name: "nothing to add to fully tagged fields",
			kind: langfeat.KindAddTags, absent: true,
			files: one("package p\n\ntype T struct‸ {\n\tA int `json:\"a\"`\n}\n"),
		},
		{
			name:     "selected field only",
			kind:     langfeat.KindAddTags,
			files:    one("package p\n\ntype T struct {\n\tA int\n\t⟪B int⟫\n}\n"),
			contains: map[string][]string{"p/p.go": {"A int\n", "`json:\"b\"`"}},
		},
		{
			name:     "a cursor on a field covers the struct",
			kind:     langfeat.KindAddTags,
			files:    one("package p\n\ntype T struct {\n\tA int\n\t‸B int\n}\n"),
			contains: map[string][]string{"p/p.go": {"`json:\"a\"`", "`json:\"b\"`"}},
		},
		{
			name:  "remove from a cursor on a field",
			kind:  langfeat.KindRemoveTags,
			files: one("package p\n\ntype T struct {\n\t‸A int `json:\"a\"`\n\tB int `json:\"b\"`\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\ntype T struct {\n\tA int\n\tB int\n}\n"},
		},
		{
			name:  "only the struct is formatted",
			kind:  langfeat.KindAddTags,
			files: one("package p\n\nfunc   f() {\n\tvar v struct‸ {\n\t\tUserID int\n\t\tHTTPPath string\n\t}\n\t_   = v\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc   f() {\n\tvar v struct {\n\t\tUserID   int    `json:\"user_id\"`\n\t\tHTTPPath string `json:\"http_path\"`\n\t}\n\t_   = v\n}\n"},
		},
		{
			name:     "a nested struct is covered",
			kind:     langfeat.KindAddTags,
			files:    one("package p\n\nvar tests []struct {\n\t‸name string\n\twant struct {\n\t\tCode int\n\t}\n}\n"),
			contains: map[string][]string{"p/p.go": {"`json:\"name\"`", "`json:\"want\"`", "`json:\"code\"`"}},
		},
		{
			name: "no removal from a cursor on a field without a tag",
			kind: langfeat.KindRemoveTags, absent: true,
			files: one("package p\n\ntype T struct {\n\tA int `json:\"a\"`\n\t‸B int\n}\n"),
		},
	})
}
