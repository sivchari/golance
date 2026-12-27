package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestCompletion_DetailAndKind checks that items describe their object the way
// gopls does: its type rather than its declaration.
func TestCompletion_DetailAndKind(t *testing.T) {
	const decls = `type shapeStruct struct{ Width int }

type shapeIface interface{ Area() int }

type shapeName string

const shapeConst = "x"

var shapeVar struct{ n int }

func shapeFunc(a int, rest ...string) error { return nil }

func shapeGeneric[T any](x T) (first, second T) { return x, x }

`
	cases := []struct {
		name, body, label, detail string
		kind                      langfeat.CompletionKind
	}{
		{"local variable", "var logLevel string\n\t_ = logL<>", "logLevel", "string", langfeat.KindVar},
		{"field", "var s shapeStruct\n\t_ = s.Wid<>", "Width", "int", langfeat.KindField},
		{"package", "_ = strin<>", "strings", `"strings"`, langfeat.KindPackage},
		{"struct type", "var _ shapeStr<>", "shapeStruct", "struct{...}", langfeat.KindStruct},
		{"interface type", "var _ shapeIf<>", "shapeIface", "interface{...}", langfeat.KindInterface},
		{"other named type", "var _ shapeNa<>", "shapeName", "string", langfeat.KindType},
		{"predeclared type", "var _ in<>", "int", "", langfeat.KindType},
		{"predeclared interface", "var _ err<>", "error", "", langfeat.KindInterface},
		{"untyped constant", "_ = shapeCon<>", "shapeConst", "string", langfeat.KindConst},
		{"anonymous struct variable", "_ = shapeVa<>", "shapeVar", "struct{...}", langfeat.KindVar},
		{"call", "shapeFu<>", "shapeFunc", "func(a int, rest ...string) error", langfeat.KindFunc},
		{"generic call", "shapeGen<>", "shapeGeneric", "func(x T) (first T, second T)", langfeat.KindFunc},
		{"imported function", "dep.NewC<>", "NewConfig", "func(name string) *dep.Config", langfeat.KindFunc},
		{"builtin", "var s []int\n\t_ = le<>", "len", "func(v Type) int", langfeat.KindFunc},
		{"variadic builtin", "var s []int\n\ts = appen<>", "append", "func(slice []Type, elems ...Type) []Type", langfeat.KindFunc},
		{"predeclared constant", "_ = tru<>", "true", "", langfeat.KindConst},
		{"nil", "var p *int\n\tp = ni<>", "nil", "", langfeat.KindVar},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := scHeader + decls + "var _ = strings.Repeat\n\nfunc f() {\n\t" + tc.body + "\n}\n"
			list := newCompletionFixture(t, src).complete(t, langfeat.CompletionOptions{})
			item, ok := findItem(list, tc.label)
			if !ok {
				t.Fatalf("no %q in %q", tc.label, completionLabels(list))
			}
			if item.Detail != tc.detail || item.Kind != tc.kind {
				t.Errorf("detail, kind = %q, %d, want %q, %d", item.Detail, item.Kind, tc.detail, tc.kind)
			}
		})
	}
}
