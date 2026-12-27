package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// allOf is the case of extracting every occurrence of an expression.
func allOf(tc *actionCase, kind, title string) actionCase {
	tc.kind, tc.title = kind, title
	return *tc
}

// command is a module whose package p is a program made of body.
func command(body string) map[string]string { return one("package main\n\n" + body) }

// noneOf is a case in which no replace-all extraction may be offered.
func noneOf(name, body string) actionCase {
	return actionCase{name: name, kind: langfeat.KindExtractVariableAll, absent: true, files: command(body)}
}

func TestRefactorings_ExtractAll(t *testing.T) {
	const (
		variable = langfeat.KindExtractVariableAll
		constant = langfeat.KindExtractConstantAll
	)
	runActionCases(t, []actionCase{
		allOf(&actionCase{
			name: "every use in the function",
			files: command(`func f(a, b int) int {
	x := ⟪a*b⟫ + 1
	if x > 0 {
		x = a*b + 2
	}
	g := func() int { return a * b }
	return (a * b) + x + g()
}

func main() { println(f(2, 3)) }`),
			contains: map[string][]string{"p/p.go": {"newVar := a*b\n\tx := newVar + 1", "x = newVar + 2", "return newVar }", "return newVar + x + g()"}},
			run:      true,
		}, variable, "Extract 4 occurrences of a*b"),
		allOf(&actionCase{
			name: "the selection need not be the first use",
			files: command(`func f(s []int) {
	println(len(s) + 1)
	println(⟪len(s) + 1⟫)
}

func main() { f([]int{1}) }`),
			contains: map[string][]string{"p/p.go": {"newVar := len(s) + 1\n\tprintln(newVar)\n\tprintln(newVar)"}},
			run:      true,
		}, variable, "Extract 2 occurrences of len(s) + 1"),
		allOf(&actionCase{
			name: "a constant",
			files: command(`func f() {
	println(⟪"hello" + "x"⟫)
	if true {
		println("hello" + "x")
	}
}

func main() { f() }`),
			contains: map[string][]string{"p/p.go": {"const newConst = \"hello\" + \"x\"\n\tprintln(newConst)", "\t\tprintln(newConst)"}},
			run:      true,
		}, constant, `Extract 2 occurrences of const expression: "hello" + "x"`),
		allOf(&actionCase{
			name: "a later write does not matter",
			files: command(`func f(a int) {
	println(⟪a + 1⟫)
	println(a + 1)
	a = 0
	println(a)
}

func main() { f(1) }`),
			contains: map[string][]string{"p/p.go": {"newVar := a + 1"}},
			run:      true,
		}, variable, "Extract 2 occurrences of a + 1"),
		allOf(&actionCase{
			name: "each pass of a loop names it anew",
			files: command(`func f() {
	for i := 0; i < 3; i++ {
		println(⟪i * 2⟫)
		println(i * 2)
	}
}

func main() { f() }`),
			contains: map[string][]string{"p/p.go": {"\t\tnewVar := i * 2\n\t\tprintln(newVar)"}},
			run:      true,
		}, variable, "Extract 2 occurrences of i * 2"),
		allOf(&actionCase{
			name: "a division that runs either way",
			files: command(`func f(a, b int) {
	println(⟪a / b⟫)
	if b > 0 {
		println(a / b)
	}
}

func main() { f(4, 2) }`),
			contains: map[string][]string{"p/p.go": {"newVar := a / b\n\tprintln(newVar)"}},
			run:      true,
		}, variable, "Extract 2 occurrences of a / b"),
		noneOf("written in between", `func f(s []int) {
	println(⟪len(s) + 1⟫)
	s = append(s, 1)
	println(len(s) + 1)
}

func main() {}`),
		noneOf("written inside a loop holding a use", `func f(a int) {
	println(⟪a + 1⟫)
	for range 3 {
		println(a + 1)
		a++
	}
}

func main() {}`),
		noneOf("address taken", `func f(a int) {
	p := &a
	println(⟪a + 1⟫)
	*p = 2
	println(a + 1)
}

func main() {}`),
		noneOf("written by a closure", `func f(a int) {
	set := func() { a = 2 }
	println(⟪a + 1⟫)
	set()
	println(a + 1)
}

func main() {}`),
		noneOf("read by a closure that runs after a write", `func f(a int) {
	println(⟪a + 1⟫)
	g := func() int { return a + 1 }
	a = 5
	println(g())
}

func main() {}`),
		noneOf("a package variable", `var v int

func set() { v = 1 }

func f() {
	println(⟪v + 1⟫)
	set()
	println(v + 1)
}

func main() {}`),
		noneOf("a field reached through a pointer", `type T struct{ n int }

func f(t, u *T) {
	println(⟪t.n + 1⟫)
	u.n = 2
	println(t.n + 1)
}

func main() {}`),
		noneOf("a call", `func g() int { return 1 }

func f() {
	println(⟪g() + 1⟫)
	println(g() + 1)
}

func main() {}`),
		noneOf("a division only some paths reach", `func f(a, b int) {
	if b > 0 {
		println(⟪a / b⟫)
	}
	if b > 1 {
		println(a / b)
	}
}

func main() {}`),
		noneOf("only one use", `func f(a int) {
	println(⟪a + 1⟫)
}

func main() {}`),
		noneOf("another variable of the same name", `func f() {
	{
		a := 1
		println(⟪a + 1⟫)
	}
	{
		a := 2
		println(a + 1)
	}
}

func main() {}`),
		noneOf("a division of a type parameter only some paths reach", `func f[T int | float64](a, b T) {
	if b > 0 {
		println(⟪a / b⟫)
		println(a / b)
	}
	if false {
		println(a / b)
	}
}

func main() {}`),
		{name: "iota means something else in each line", kind: constant, absent: true, files: command(`func f() {
	const (
		a = ⟪iota * 2⟫
		b = iota * 2
	)
	println(a, b)
}

func main() {}`)},
		noneOf("a slice converted from", `func f(b []byte) {
	println(⟪string(b) + "x"⟫)
	b[0] = 'y'
	println(string(b) + "x")
}

func main() {}`),
		noneOf("the length of a map", `func f(m map[int]int) {
	println(⟪len(m) + 1⟫)
	m[1] = 1
	println(len(m) + 1)
}

func main() {}`),
		noneOf("a method with a pointer receiver in between", `type T struct{ n int }

func (t *T) inc() { t.n++ }

func f(t T) {
	println(⟪t.n + 1⟫)
	t.inc()
	println(t.n + 1)
}

func main() {}`),
		noneOf("a backward jump", `func f(a int) {
again:
	println(⟪a + 1⟫)
	println(a + 1)
	a++
	if a < 3 {
		goto again
	}
}

func main() {}`),
	})
}
