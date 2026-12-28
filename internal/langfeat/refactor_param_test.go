package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

func TestRefactorings_RemoveUnusedParam(t *testing.T) {
	const title = "Remove unused parameter"
	runActionCases(t, []actionCase{
		{
			name: "drops the argument from every call", run: true,
			kind: langfeat.KindRemoveUnusedParam, title: title,
			files:    program("func f(a int, unu‸sed string, b int) int { return a + b }\n\nfunc main() {\n\tfmt.Println(f(1, \"x\", 2), f(3, \"y\", 4))\n}\n"),
			contains: map[string][]string{"p/p.go": {"func f(a int, b int) int", "f(1, 2), f(3, 4)"}},
		},
		{
			name: "name sharing a type", run: true,
			kind:     langfeat.KindRemoveUnusedParam,
			files:    program("func f(a, unu‸sed int) int { return a }\n\nfunc main() {\n\tfmt.Println(f(1, 2))\n}\n"),
			contains: map[string][]string{"p/p.go": {"func f(a int) int", "f(1)"}},
		},
		{
			name:     "variadic",
			kind:     langfeat.KindRemoveUnusedParam,
			files:    one("package p\n\nfunc f(a int, re‸st ...int) int { return a }\n\nvar v = f(1, 2, 3)\n"),
			contains: map[string][]string{"p/p.go": {"func f(a int) int", "f(1)"}},
		},
		{
			name:     "only parameter",
			kind:     langfeat.KindRemoveUnusedParam,
			files:    one("package p\n\nfunc f(_ ‸int) {}\n\nfunc g() { f(1) }\n"),
			contains: map[string][]string{"p/p.go": {"func f() {}", "f()"}},
		},
		{
			name: "calls in other packages, orphaning an import",
			kind: langfeat.KindRemoveUnusedParam,
			files: map[string]string{
				"p/p.go": "package p\n\nfunc F(a int, unu‸sed string) int { return a }\n",
				"q/q.go": "package q\n\nimport (\n\t\"os\"\n\n\t\"example.com/m/p\"\n)\n\nvar v = p.F(1, os.DevNull)\n",
			},
			want: map[string]string{
				"p/p.go": "package p\n\nfunc F(a int) int { return a }\n",
				"q/q.go": "package q\n\nimport (\n\t\"example.com/m/p\"\n)\n\nvar v = p.F(1)\n",
			},
		},
		{
			name: "used as a value",
			kind: langfeat.KindRemoveUnusedParam, absent: true,
			files: one("package p\n\nfunc f(unu‸sed int) {}\n\nvar v = f\n"),
		},
		{
			name: "used as a value elsewhere",
			kind: langfeat.KindRemoveUnusedParam, unsafe: true,
			files: map[string]string{
				"p/p.go": "package p\n\nfunc F(unu‸sed int) {}\n",
				"q/q.go": "package q\n\nimport \"example.com/m/p\"\n\nvar v = p.F\n",
			},
		},
		{
			name: "argument with effects",
			kind: langfeat.KindRemoveUnusedParam, absent: true,
			files: one("package p\n\nfunc g() int { return 1 }\n\nfunc f(unu‸sed int) {}\n\nfunc h() { f(g()) }\n"),
		},
		{
			name: "argument holding the last use of a variable",
			kind: langfeat.KindRemoveUnusedParam, absent: true,
			files: one("package p\n\nfunc f(unu‸sed int) {}\n\nfunc h() {\n\tx := 1\n\tf(x)\n}\n"),
		},
		{
			name: "used parameter",
			kind: langfeat.KindRemoveUnusedParam, absent: true,
			files: one("package p\n\nfunc f(a‸ int) int { return a }\n"),
		},
		{
			name: "method",
			kind: langfeat.KindRemoveUnusedParam, absent: true,
			files: one("package p\n\ntype T struct{}\n\nfunc (T) f(unu‸sed int) {}\n"),
		},
		{
			// Such a file is checked apart from the package, and still updated.
			name: "call in a build-constrained file is updated too",
			kind: langfeat.KindRemoveUnusedParam,
			files: map[string]string{
				"p/p.go":     "package p\n\nfunc f(unu‸sed int) {}\n",
				"p/other.go": "//go:build never\n\npackage p\n\nfunc g() { f(1) }\n",
			},
			contains: map[string][]string{"p/other.go": {"func g() { f() }"}},
		},
		{
			name: "a build-constrained file declaring the function again",
			kind: langfeat.KindRemoveUnusedParam,
			files: map[string]string{
				"p/p.go":     "package p\n\nfunc f(unu‸sed int) {}\n",
				"p/other.go": "//go:build never\n\npackage p\n\nfunc f(used int) { _ = used }\n",
			},
			unsafe: true,
		},
		{
			name: "a build-constrained file with an unresolved use",
			kind: langfeat.KindRemoveUnusedParam,
			files: map[string]string{
				"p/p.go":     "package p\n\nfunc f(unu‸sed int) {}\n",
				"p/other.go": "//go:build never\n\npackage p\n\nfunc g() { missing.f(1) }\n",
			},
			unsafe: true,
		},
	})
}

func TestRefactorings_MoveParam(t *testing.T) {
	const left, right = langfeat.KindMoveParamLeft, langfeat.KindMoveParamRight
	runActionCases(t, []actionCase{
		{
			name: "swaps within a group and in every call", run: true,
			kind: right, title: "Move parameter right",
			files:    program("func f(‸a, b int, c string) { fmt.Println(a, b, c) }\n\nfunc main() {\n\tf(1, 2, \"x\")\n}\n"),
			contains: map[string][]string{"p/p.go": {"func f(b, a int, c string)", "f(2, 1, \"x\")"}},
		},
		{
			name: "names together those that come to share a type",
			kind: left, title: "Move parameter left",
			files: one("package p\n\nfunc f(a int, b‸ string, c int) {}\n\nfunc g() { f(1, \"x\", 2) }\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc f(b string, a, c int) {}\n\nfunc g() { f(\"x\", 1, 2) }\n"},
		},
		{
			name:  "the type of a group stands for its first name",
			kind:  right,
			files: one("package p\n\nfunc f(a, b in‸t, c string) {}\n\nfunc g() { f(1, 2, \"x\") }\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc f(b, a int, c string) {}\n\nfunc g() { f(2, 1, \"x\") }\n"},
		},
		{
			name:  "unnamed parameters",
			kind:  right,
			files: one("package p\n\nfunc f(in‸t, string) {}\n\nfunc g() { f(1, \"x\") }\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc f(string, int) {}\n\nfunc g() { f(\"x\", 1) }\n"},
		},
		{
			// The declaration is put on one line, the call keeps its own.
			name: "calls in other packages",
			kind: left,
			files: map[string]string{
				"p/p.go": "package p\n\nfunc F(\n\ta int,\n\tb‸ string,\n) {\n}\n",
				"q/q.go": "package q\n\nimport \"example.com/m/p\"\n\nfunc g() {\n\tp.F(\n\t\t1,\n\t\t\"x\",\n\t)\n}\n",
			},
			want: map[string]string{
				"p/p.go": "package p\n\nfunc F(b string, a int) {\n}\n",
				"q/q.go": "package q\n\nimport \"example.com/m/p\"\n\nfunc g() {\n\tp.F(\n\t\t\"x\",\n\t\t1,\n\t)\n}\n",
			},
		},
		{
			name: "call in a build-constrained file",
			kind: left,
			files: map[string]string{
				"p/p.go":     "package p\n\nfunc f(a int, b‸ string) {}\n\nfunc h() { f(2, \"y\") }\n",
				"p/other.go": "//go:build never\n\npackage p\n\nfunc g() { f(1, \"x\") }\n",
			},
			contains: map[string][]string{"p/p.go": {"f(\"y\", 2)"}, "p/other.go": {"f(\"x\", 1)"}},
		},
		{
			name: "first parameter",
			kind: left, absent: true,
			files: one("package p\n\nfunc f(a‸ int, b string) {}\n"),
		},
		{
			name: "last parameter",
			kind: right, absent: true,
			files: one("package p\n\nfunc f(a int, b‸ string) {}\n"),
		},
		{
			name: "variadic parameter",
			kind: left, absent: true,
			files: one("package p\n\nfunc f(a int, b‸ ...int) {}\n"),
		},
		{
			name: "past the variadic parameter",
			kind: right, absent: true,
			files: one("package p\n\nfunc f(a‸ int, b ...int) {}\n"),
		},
		{
			name: "method",
			kind: left, absent: true,
			files: one("package p\n\ntype T struct{}\n\nfunc (T) f(a int, b‸ string) {}\n"),
		},
		{
			name: "used as a value",
			kind: left, absent: true,
			files: one("package p\n\nfunc f(a int, b‸ string) {}\n\nvar v = f\n"),
		},
		{
			name: "arguments with effects",
			kind: left, absent: true,
			files: one("package p\n\nfunc g() int { return 1 }\n\nfunc f(a int, b‸ int) {}\n\nfunc h() { f(g(), g()) }\n"),
		},
		{
			// The call cannot change a constant, whichever is evaluated first.
			name:  "a constant beside an argument with effects",
			kind:  left,
			files: one("package p\n\nconst c = 2\n\nfunc g() int { return 1 }\n\nfunc f(a int, b‸ int) {}\n\nfunc h() { f(g(), c) }\n"),
			want:  map[string]string{"p/p.go": "package p\n\nconst c = 2\n\nfunc g() int { return 1 }\n\nfunc f(b, a int) {}\n\nfunc h() { f(c, g()) }\n"},
		},
		{
			name: "a variable an argument may change",
			kind: left, absent: true,
			files: one("package p\n\nvar v int\n\nfunc g() int { v++; return v }\n\nfunc f(a int, b‸ int) {}\n\nfunc h() { f(g(), v) }\n"),
		},
		{
			name: "another call's results passed through",
			kind: left, absent: true,
			files: one("package p\n\nfunc g() (int, int) { return 1, 2 }\n\nfunc f(a int, b‸ int) {}\n\nfunc h() { f(g()) }\n"),
		},
		{
			name: "a moved argument that calls the function",
			kind: left, unsafe: true,
			files: one("package p\n\nfunc f(a func(), b‸ int) {}\n\nfunc g() { f(func() { f(nil, 1) }, 2) }\n"),
		},
		{
			name: "comment among the parameters",
			kind: left, absent: true,
			files: one("package p\n\nfunc f(\n\ta int, // first\n\tb‸ string,\n) {\n}\n"),
		},
		{
			name: "comment beside an argument",
			kind: left, absent: true,
			files: one("package p\n\nfunc f(a int, b‸ string) {}\n\nfunc g() {\n\tf(\n\t\t1, // one\n\t\t\"x\",\n\t)\n}\n"),
		},
	})
}
