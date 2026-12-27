package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

func TestRefactorings_InlineVariable(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "only use removes the declaration", run: true,
			kind: langfeat.KindInlineVariable, title: `Inline variable "x"`,
			files:    program("func main() {\n\ta, b := 2, 3\n\tx := a + b\n\tfmt.Println(x‸ * 2)\n}\n"),
			contains: map[string][]string{"p/p.go": {"a, b := 2, 3\n\tfmt.Println((a + b) * 2)"}},
		},
		{
			name: "one of several uses keeps it", run: true,
			kind:     langfeat.KindInlineVariable,
			files:    program("func main() {\n\tconst n = 2\n\tx := n\n\tfmt.Println(x‸, x)\n}\n"),
			contains: map[string][]string{"p/p.go": {"x := n\n\tfmt.Println(n, x)"}},
		},
		{
			name: "keeps the declared type", run: true,
			kind:     langfeat.KindInlineVariable,
			files:    program("func main() {\n\tvar x float64 = 1\n\tfmt.Printf(\"%T\\n\", x‸)\n}\n"),
			contains: map[string][]string{"p/p.go": {"float64(1)"}},
		},
		{
			name: "call moves to the only use in the next statement", run: true,
			kind:  langfeat.KindInlineVariable,
			files: program("func g() int { fmt.Println(\"g\"); return 1 }\n\nfunc main() {\n\tx := g()\n\tfmt.Println(x‸)\n}\n"),
		},
		{
			name: "call does not move past another statement",
			kind: langfeat.KindInlineVariable, absent: true,
			files: one("package p\n\nfunc g() int { return 1 }\n\nfunc f() int {\n\tx := g()\n\tg()\n\treturn x‸\n}\n"),
		},
		{
			name: "reassigned variable",
			kind: langfeat.KindInlineVariable, absent: true,
			files: one("package p\n\nfunc f() int {\n\tx := 1\n\tx++\n\treturn x‸\n}\n"),
		},
		{
			name: "operand changed later",
			kind: langfeat.KindInlineVariable, absent: true,
			files: one("package p\n\nfunc f() int {\n\ty := 1\n\tx := y\n\ty++\n\treturn x‸ + y\n}\n"),
		},
		{
			name: "shadowed operand",
			kind: langfeat.KindInlineVariable, absent: true,
			files: one("package p\n\nfunc f() int {\n\ty := 1\n\tx := y\n\t{\n\t\ty := 2\n\t\t_ = y\n\t\treturn x‸\n\t}\n}\n"),
		},
	})
}

func TestRefactorings_InlineCall(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "single return expression", run: true,
			kind: langfeat.KindInlineCall, title: "Inline call to add",
			files:    program("func add(a, b int) int { return a + b }\n\nfunc main() {\n\tx := 3\n\tfmt.Println(2 * ⟪add⟫(x, 4))\n}\n"),
			contains: map[string][]string{"p/p.go": {"2 * (x + 4)"}},
		},
		{
			name: "argument with a call keeps its evaluation", run: true,
			kind:     langfeat.KindInlineCall,
			files:    program("func twice(n int) int { return n + n }\n\nvar c int\n\nfunc next() int { c++; return c }\n\nfunc main() {\n\tfmt.Println(⟪twice⟫(next()), c)\n}\n"),
			contains: map[string][]string{"p/p.go": {"func(n int) int { return n + n }(next())"}},
		},
		{
			name: "address argument stays grouped under a selector", run: true,
			kind:     langfeat.KindInlineCall,
			files:    program("type S struct{ T struct{ K string } }\n\nfunc drop(m map[string]int, p *S) { delete(m, p.T.K) }\n\nfunc main() {\n\tm := map[string]int{\"\": 1}\n\t⟪drop⟫(m, &S{})\n\tfmt.Println(len(m))\n}\n"),
			contains: map[string][]string{"p/p.go": {"delete(m, (&S{}).T.K)"}},
		},
		{
			name: "value built once is not moved into a loop", run: true,
			kind:     langfeat.KindInlineCall,
			files:    program("type T struct{ n int }\n\nfunc fill(dst []*T, p *T) {\n\tfor i := range dst {\n\t\tdst[i] = p\n\t}\n}\n\nfunc main() {\n\ts := make([]*T, 2)\n\t⟪fill⟫(s, &T{})\n\tfmt.Println(s[0] == s[1])\n}\n"),
			contains: map[string][]string{"p/p.go": {"}(s, &T{})"}},
		},
		{
			name: "statements", run: true,
			kind:     langfeat.KindInlineCall,
			files:    program("func show(s string) {\n\tfmt.Println(\"<\" + s)\n\tfmt.Println(s + \">\")\n}\n\nfunc main() {\n\t⟪show⟫(\"a\")\n}\n"),
			contains: map[string][]string{"p/p.go": {"func main() {\n\tfmt.Println(\"<\" + \"a\")\n\tfmt.Println(\"a\" + \">\")\n}"}},
		},
		{
			name: "statements that declare get a block", run: true,
			kind:  langfeat.KindInlineCall,
			files: program("func show() {\n\tv := 1\n\tfmt.Println(v)\n}\n\nfunc main() {\n\tv := 2\n\t⟪show⟫()\n\tfmt.Println(v)\n}\n"),
		},
		{
			name: "defer keeps a function around it", run: true,
			kind:  langfeat.KindInlineCall,
			files: program("func f() {\n\tdefer fmt.Println(\"last\")\n\tfmt.Println(\"first\")\n}\n\nfunc main() {\n\t⟪f⟫()\n\tfmt.Println(\"after\")\n}\n"),
		},
		{
			name: "early return keeps a function around it", run: true,
			kind:  langfeat.KindInlineCall,
			files: program("func f(n int) string {\n\tif n > 0 {\n\t\treturn \"p\"\n\t}\n\treturn \"n\"\n}\n\nfunc main() {\n\tfmt.Println(⟪f⟫(1))\n}\n"),
		},
		{
			name: "pointer method", run: true,
			kind: langfeat.KindInlineCall, title: "Inline call to inc",
			files: program("type T struct{ n int }\n\nfunc (t *T) inc(by int) {\n\tt.n += by\n}\n\nfunc main() {\n\tvar v T\n\tv.⟪inc⟫(2)\n\tfmt.Println(v.n)\n}\n"),
		},
		{
			name: "value method does not change the receiver", run: true,
			kind:  langfeat.KindInlineCall,
			files: program("type T struct{ n int }\n\nfunc (t T) bump() int {\n\tt.n++\n\treturn t.n\n}\n\nfunc main() {\n\tv := T{1}\n\tfmt.Println(v.⟪bump⟫(), v.n)\n}\n"),
		},
		{
			name: "variadic", run: true,
			kind:  langfeat.KindInlineCall,
			files: program("func n(xs ...int) int { return len(xs) }\n\nfunc main() {\n\tfmt.Println(⟪n⟫(1, 2, 3))\n}\n"),
		},
		{
			name: "from another package",
			kind: langfeat.KindInlineCall, title: "Inline call to Greet",
			files: map[string]string{
				"q/q.go": "package q\n\nimport \"strings\"\n\nconst Mark = \"!\"\n\nfunc Greet(s string) string { return strings.ToUpper(s) + Mark }\n",
				"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nfunc f() string {\n\treturn q.⟪Greet⟫(\"a\")\n}\n",
			},
			contains: map[string][]string{"p/p.go": {`return strings.ToUpper("a") + q.Mark`, `"strings"`}},
		},
		{
			name: "last use of an import goes with the call",
			kind: langfeat.KindInlineCall,
			files: map[string]string{
				"q/q.go": "package q\n\nfunc One() int { return 1 }\n",
				"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nfunc f() int {\n\treturn q.⟪One⟫()\n}\n",
			},
			want: map[string]string{"p/p.go": "package p\n\nfunc f() int {\n\treturn 1\n}\n"},
		},
		{
			name: "unexported name of another package is not offered",
			kind: langfeat.KindInlineCall, absent: true,
			files: map[string]string{
				"q/q.go": "package q\n\nvar hidden = 1\n\nfunc Get() int { return hidden }\n",
				"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar v = q.⟪Get⟫()\n",
			},
		},
		{
			name: "unexported field of another package is not offered",
			kind: langfeat.KindInlineCall, absent: true,
			files: map[string]string{
				"q/q.go": "package q\n\ntype T struct{ n int }\n\nfunc New() T { return T{n: 1} }\n",
				"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar v = q.⟪New⟫()\n",
			},
		},
		{
			name: "standard library function using an internal package is not offered",
			kind: langfeat.KindInlineCall, absent: true,
			files: one("package p\n\nimport \"strings\"\n\nvar v = strings.⟪Compare⟫(\"a\", \"b\")\n"),
		},
		{
			name: "generic callee",
			kind: langfeat.KindInlineCall, absent: true,
			files: one("package p\n\nfunc id[T any](v T) T { return v }\n\nvar v = ⟪id⟫(1)\n"),
		},
		{
			name: "shadowed name at the call",
			kind: langfeat.KindInlineCall, absent: true,
			files: one("package p\n\nvar base = 1\n\nfunc get() int { return base }\n\nfunc f() int {\n\tbase := 2\n\t_ = base\n\treturn ⟪get⟫()\n}\n"),
		},
	})
}
