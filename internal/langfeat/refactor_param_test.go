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
