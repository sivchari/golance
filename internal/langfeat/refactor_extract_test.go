package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// program wraps declarations into a runnable package.
func program(src string) map[string]string {
	return map[string]string{"p/p.go": "package main\n\nimport \"fmt\"\n\n" + src}
}

// iota counts the lines of its declaration, so it cannot move off any but the
// first, nor off one the following lines repeat.
func TestRefactorings_ExtractIota(t *testing.T) {
	consts := func(specs string) map[string]string {
		return program("func main() {\n\tconst (\n" + specs + "\t)\n\tfmt.Println(a, b)\n}\n")
	}
	runActionCases(t, []actionCase{
		{
			name: "a later line",
			kind: langfeat.KindExtractConstant, absent: true,
			files: consts("\t\ta = iota\n\t\tb = ⟪iota * 2⟫\n"),
		},
		{
			name: "the first line, repeated by the next",
			kind: langfeat.KindExtractConstant, absent: true,
			files: consts("\t\ta = ⟪iota * 2⟫\n\t\tb\n"),
		},
		{
			name: "as a function body",
			kind: langfeat.KindExtractFunction, absent: true,
			files: consts("\t\ta = iota\n\t\tb = ⟪iota * 2⟫\n"),
		},
		{
			name: "the first line, not repeated", run: true,
			kind:     langfeat.KindExtractConstant,
			files:    consts("\t\ta = ⟪iota + 1⟫\n\t\tb = 5\n"),
			contains: map[string][]string{"p/p.go": {"const newConst = iota + 1\n", "a = newConst"}},
		},
		{
			name: "a declaration of its own", run: true,
			kind:     langfeat.KindExtractVariable,
			files:    program("func main() {\n\ta := ⟪func() int {\n\t\tconst b = iota + 1\n\t\treturn b\n\t}()⟫\n\tfmt.Println(a)\n}\n"),
			contains: map[string][]string{"p/p.go": {"newVar := func() int {"}},
		},
	})
}

func TestRefactorings_ExtractVariable(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "a generic function needs the call to infer its types",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nfunc id[T any](v T) T { return v }\n\nfunc f() int {\n\treturn ⟪id⟫(1)\n}\n"),
		},
		{
			name: "expression in a statement", run: true,
			kind: langfeat.KindExtractVariable, title: "Extract variable",
			files:    program("func main() {\n\ta, b := 2, 3\n\tfmt.Println(⟪a * b⟫ + 1)\n}\n"),
			contains: map[string][]string{"p/p.go": {"newVar := a * b\n\tfmt.Println(newVar + 1)"}},
		},
		{
			name: "constant",
			kind: langfeat.KindExtractConstant, title: "Extract constant",
			files:    one("package p\n\nfunc f() int {\n\treturn ⟪60 * 60⟫ * 24\n}\n"),
			contains: map[string][]string{"p/p.go": {"const newConst = 60 * 60", "return newConst * 24"}},
		},
		{
			name: "name already taken", run: true,
			kind:     langfeat.KindExtractVariable,
			files:    program("func main() {\n\tnewVar := 1\n\tfmt.Println(newVar, ⟪newVar + 1⟫)\n}\n"),
			contains: map[string][]string{"p/p.go": {"newVar1 := newVar + 1"}},
		},
		{
			name: "call with two results", run: true,
			kind:  langfeat.KindExtractVariable,
			files: program("func two() (int, string) { return 1, \"a\" }\n\nfunc main() {\n\tfmt.Println(⟪two()⟫)\n}\n"),
		},
		{
			name: "loop condition is not hoisted",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nfunc f(n int) {\n\tfor i := 0; ⟪i < n⟫; i++ {\n\t}\n}\n"),
		},
		{
			name: "element of an elided type has none outside its literal",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nfunc f() []struct{ n int } {\n\treturn []struct{ n int }{⟪{n: 1}⟫}\n}\n"),
		},
		{
			name: "short-circuit operand with a call is not hoisted",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nfunc g() bool { return true }\n\nfunc f(ok bool) bool {\n\treturn ok && ⟪g()⟫\n}\n"),
		},
		{
			name: "local operand may move past a call", run: true,
			kind:  langfeat.KindExtractVariable,
			files: program("func g() int { return 1 }\n\nfunc main() {\n\tn := 3\n\tfmt.Println(g() + ⟪n * 2⟫)\n}\n"),
		},
		{
			name: "captured variable stays behind the call",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nfunc f() int {\n\tn := 0\n\tg := func() int { n++; return n }\n\treturn g() + ⟪n * 2⟫\n}\n"),
		},
		{
			name: "not above the init statement that assigns it",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nfunc f(n int) {\n\tif n = 5; ⟪n * 2⟫ > 3 {\n\t}\n}\n"),
		},
		{
			name: "not above the nil check guarding it",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\ntype T struct{ n int }\n\nfunc f(t *T) bool {\n\treturn t != nil && ⟪t.n > 0⟫\n}\n"),
		},
		{
			name: "not past a call that runs first",
			kind: langfeat.KindExtractVariable, absent: true,
			files: one("package p\n\nvar n int\n\nfunc g() int { n++; return n }\n\nfunc f() int {\n\treturn g() + ⟪n * 2⟫\n}\n"),
		},
	})
}

func TestRefactorings_ExtractFunction(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "a selection running past the end of a function literal", run: true,
			kind: langfeat.KindExtractFunction, title: "Extract function",
			files:    program("func main() {\n\tfor i := range 2 {\n\t\tg := func() {\n\t\t\t⟪fmt.Println(i)\n\t\t\tfmt.Println(i + 1)\n\t\t}⟫\n\t\tg()\n\t}\n}\n"),
			contains: map[string][]string{"p/p.go": {"g := func() {\n\t\t\tnewFunction(i)\n\t\t}", "func newFunction(i int) {"}},
		},
		{
			name: "a selection running past the end of a call taking the literal", run: true,
			kind: langfeat.KindExtractFunction, title: "Extract function",
			files:    program("func run(f func()) { f() }\n\nfunc main() {\n\tfor i := range 2 {\n\t\trun(func() {\n\t\t\t⟪fmt.Println(i)\n\t\t}) // done\n\t}⟫\n}\n"),
			contains: map[string][]string{"p/p.go": {"run(func() {\n\t\t\tnewFunction(i)\n\t\t}) // done", "func newFunction(i int) {"}},
		},
		{
			name: "a selection running into the statement after its block",
			kind: langfeat.KindExtractFunction, absent: true,
			files: one("package p\n\nfunc f(n int) int {\n\tif n > 0 {\n\t\t⟪return n\n\t}\n\treturn 0⟫\n}\n"),
		},
		{
			name: "returns spanning lines are rewritten", run: true,
			kind: langfeat.KindExtractFunction, title: "Extract function",
			files: program("type T struct{ a, b int }\n\nfunc f(n int) (T, error) {\n\t⟪if n > 0 {\n\t\treturn T{\n\t\t\ta: n,\n\t\t\tb: n,\n\t\t}, nil\n\t}⟫\n\treturn T{}, nil\n}\n\nfunc main() {\n\tfmt.Println(f(1))\n\tfmt.Println(f(0))\n}\n"),
		},
		{
			name: "a type declared in the function cannot leave it",
			kind: langfeat.KindExtractFunction, absent: true,
			files: one("package p\n\nfunc f() int {\n\ttype pair struct{ a int }\n\tv := pair{a: 1}\n\t⟪n := v.a + 1⟫\n\treturn n\n}\n"),
		},
		{
			name: "a constant declared in the function cannot leave it",
			kind: langfeat.KindExtractFunction, absent: true,
			files: one("package p\n\nfunc f(v int) int {\n\tconst step = 2\n\t⟪n := v + step⟫\n\treturn n\n}\n"),
		},
		{
			name: "parameters and a result", run: true,
			kind: langfeat.KindExtractFunction, title: "Extract function",
			files:    program("func main() {\n\ta, b := 2, 3\n\t⟪sum := a + b\n\tsum *= 2⟫\n\tfmt.Println(sum)\n}\n"),
			contains: map[string][]string{"p/p.go": {"sum := newFunction(a, b)", "func newFunction(a int, b int) int {"}},
		},
		{
			name: "mutated variable comes back", run: true,
			kind:     langfeat.KindExtractFunction,
			files:    program("func main() {\n\tn := 1\n\t⟪n++\n\tn *= 10⟫\n\tfmt.Println(n)\n}\n"),
			contains: map[string][]string{"p/p.go": {"n = newFunction(n)"}},
		},
		{
			name: "early return", run: true,
			kind: langfeat.KindExtractFunction,
			files: program(`func f(n int) (int, error) {
	⟪if n < 0 {
		return 0, fmt.Errorf("negative")
	}
	n += 1⟫
	return n * 2, nil
}

func main() {
	fmt.Println(f(1))
	fmt.Println(f(-1))
}
`),
		},
		{
			name: "selection that always returns", run: true,
			kind:     langfeat.KindExtractFunction,
			files:    program("func f(n int) string {\n\t⟪if n > 0 {\n\t\treturn \"pos\"\n\t}\n\treturn \"neg\"⟫\n}\n\nfunc main() {\n\tfmt.Println(f(1), f(-1))\n}\n"),
			contains: map[string][]string{"p/p.go": {"return newFunction(n)"}},
		},
		{
			name: "write through a pointer", run: true,
			kind:  langfeat.KindExtractFunction,
			files: program("type T struct{ n int }\n\nfunc main() {\n\tt := T{1}\n\t⟪t.n = 5⟫\n\tfmt.Println(t.n)\n}\n"),
		},
		{
			name: "array element", run: true,
			kind:  langfeat.KindExtractFunction,
			files: program("func main() {\n\tvar a [3]int\n\t⟪a[1] = 7⟫\n\tfmt.Println(a)\n}\n"),
		},
		{
			name: "escaping closure that writes a captured variable is refused",
			kind: langfeat.KindExtractFunction, absent: true,
			files: program("func main() {\n\ttotal := 0\n\t⟪add := func(n int) { total += n }\n\tadd(2)⟫\n\tfmt.Println(total)\n\tadd(3)\n\tfmt.Println(total)\n}\n"),
		},
		{
			name: "closure writing a variable not read afterwards", run: true,
			kind:  langfeat.KindExtractFunction,
			files: program("func main() {\n\ttotal := 0\n\t⟪add := func(n int) { total += n }\n\tadd(2)\n\tfmt.Println(total)⟫\n}\n"),
		},
		{
			name: "generic", run: true,
			kind:     langfeat.KindExtractFunction,
			files:    program("func first[T any](xs []T) T {\n\t⟪x := xs[0]⟫\n\treturn x\n}\n\nfunc main() {\n\tfmt.Println(first([]int{4}))\n}\n"),
			contains: map[string][]string{"p/p.go": {"func newFunction[T any](xs []T) T {"}},
		},
		{
			name: "method uses the receiver", run: true,
			kind: langfeat.KindExtractMethod, title: "Extract method",
			files:    program("type T struct{ n int }\n\nfunc (t *T) Run() int {\n\t⟪t.n++\n\tv := t.n * 2⟫\n\treturn v\n}\n\nfunc main() {\n\tt := &T{}\n\tfmt.Println(t.Run(), t.n)\n}\n"),
			contains: map[string][]string{"p/p.go": {"v := t.newMethod()", "func (t *T) newMethod() int {"}},
		},
		{
			name: "expression is left to extract variable, as in gopls",
			kind: langfeat.KindExtractFunction, absent: true,
			files: program("func main() {\n\ta := 3\n\tfmt.Println(⟪a*a + 1⟫)\n}\n"),
		},
		{
			name: "break out of an outer loop is refused",
			kind: langfeat.KindExtractFunction, absent: true,
			files: one("package p\n\nfunc f() {\n\tfor {\n\t\t⟪break⟫\n\t}\n}\n"),
		},
		{
			name: "defer is refused",
			kind: langfeat.KindExtractFunction, absent: true,
			files: one("package p\n\nfunc g() {}\n\nfunc f() {\n\t⟪defer g()⟫\n}\n"),
		},
		{
			name: "cursor only",
			kind: langfeat.KindExtractFunction, absent: true,
			files: one("package p\n\nfunc f() {\n\t_ = 1‸\n}\n"),
		},
	})
}

func TestRefactorings_ExtractToNewFile(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "function with its doc and imports",
			kind: langfeat.KindExtractToNewFile, title: "Extract declarations to new file",
			files: one("// Copyright.\n\n//go:build !never\n\npackage p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n// Up upper-cases.\nfunc ‸Up(s string) string {\n\treturn strings.ToUpper(s)\n}\n\nfunc Show() { fmt.Println(Up(\"a\")) }\n"),
			want: map[string]string{
				"p/up.go": "// Copyright.\n\n//go:build !never\n\npackage p\n\nimport (\n\t\"strings\"\n)\n\n// Up upper-cases.\nfunc Up(s string) string {\n\treturn strings.ToUpper(s)\n}\n",
				"p/p.go":  "// Copyright.\n\n//go:build !never\n\npackage p\n\nimport (\n\t\"fmt\"\n)\n\nfunc Show() { fmt.Println(Up(\"a\")) }\n",
			},
		},
		{
			name: "selection of two declarations, one file name taken",
			kind: langfeat.KindExtractToNewFile,
			files: map[string]string{
				"p/p.go": "package p\n\n⟪type T struct{}\n\nfunc (T) M() {}⟫\n",
				"p/t.go": "package p\n",
			},
			contains: map[string][]string{"p/t.1.go": {"type T struct{}", "func (T) M() {}"}},
		},
		{
			name:  "last declaration holding the only use of an import",
			kind:  langfeat.KindExtractToNewFile,
			files: one("package p\n\nimport \"fmt\"\n\nvar v = 1\n\nfunc ‸Show() {\n\tfmt.Println(v)\n}\n"),
			want: map[string]string{
				"p/p.go":    "package p\n\nvar v = 1\n",
				"p/show.go": "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc Show() {\n\tfmt.Println(v)\n}\n",
			},
		},
		{
			name: "cursor inside a body",
			kind: langfeat.KindExtractToNewFile, absent: true,
			files: one("package p\n\nfunc F() {\n\t‸\n}\n"),
		},
		{
			name: "init keeps its place",
			kind: langfeat.KindExtractToNewFile, absent: true,
			files: one("package p\n\nfunc ‸init() {}\n"),
		},
		{
			name: "variable initialized by a call keeps its place",
			kind: langfeat.KindExtractToNewFile, absent: true,
			files: one("package p\n\nfunc g() int { return 1 }\n\n‸var v = g()\n"),
		},
	})
}
