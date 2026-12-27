package langfeat_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// TestSignatureHelp_Target pins which function gopls describes at a
// position, marked "|", and the parameter it marks, -1 for none.
func TestSignatureHelp_Target(t *testing.T) {
	const decls = `package signature

type targetFunc func(int)

type targetBox struct{ f func() }

func targetOuter(a, b int) {}

func targetInner(c int) int { return c }

func targetNone() {}

func targetVariadic(nums ...int) int { return 0 }

// targetGeneric is documented.
func targetGeneric[T any](x T) {}

func targetPair[K comparable, V any](k K, v V) {}

`
	tests := []struct {
		name     string
		body     string
		inString bool
		want     string
		active   int
		params   []string
		doc      string
	}{
		{name: "the first argument", body: "targetOuter(|1, 2)", want: "targetOuter(a int, b int)", active: 0, params: []string{"a int", "b int"}},
		{name: "past a variadic parameter", body: "targetVariadic(1, 2, 3, |4)", want: "targetVariadic(nums ...int) int", active: 0, params: []string{"nums ...int"}},
		{name: "the called function's name", body: "targetOuter(target|Inner(1), 2)", want: "targetInner(c int) int", active: -1},
		{name: "its own name is its call", body: "target|Outer(1, 2)", want: "targetOuter(a int, b int)", active: -1},
		{name: "a function passed as a value", body: "f := target|Inner\n\t_ = f", want: "targetInner(c int) int", active: -1},
		{name: "among the arguments", body: "targetOuter(1, |2)", want: "targetOuter(a int, b int)", active: 1},
		{name: "no parameter to mark", body: "targetNone(|)", want: "targetNone()", active: -1},
		{name: "inside a composite literal", body: "targetOuter(len([]int{|1}), 2)"},
		{name: "inside a string", body: "println(\"a|b\")"},
		{name: "inside a string, help already showing", body: "println(\"a|b\")", inString: true, want: "println(args ...Type)"},
		{name: "a conversion", body: "_ = target|Func(nil)"},
		{name: "an explicit type argument", body: "targetGeneric[int](|1)", want: "targetGeneric(x int)", active: 0, doc: "targetGeneric is documented."},
		{name: "the name before type arguments", body: "target|Generic[int](1)", want: "targetGeneric[T any](x T)", active: -1, doc: "targetGeneric is documented."},
		{name: "explicit type arguments", body: "targetPair[int, string](1, | \"\")", want: "targetPair(k int, v string)", active: 1},
		{name: "a map of functions", body: "var byName map[string]func(x int)\n\tbyName[\"a\"](|1)", want: "func(x int)", active: 0},
		{name: "a function without a name", body: "var fs []func(x int)\n\tfs[0](|1)", want: "func(x int)", active: 0},
		{name: "the error method", body: "var err error\n\t_ = err.Error(|)", want: "Error() string", active: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := decls + "func targetUse() {\n\t" + tt.body + "\n}\n"
			offset := strings.Index(src, "|")
			src = src[:offset] + src[offset+1:]
			reader := overlay.New()
			cp, path := newCheckedPackageOverlay(t, reader, "signature", "target.go", src)
			var opts []langfeat.HoverOption
			if tt.inString {
				opts = append(opts, langfeat.WithinString())
			}
			got, err := langfeat.SignatureHelp(cp, path, offset, opts...)
			if err != nil {
				t.Fatalf("SignatureHelp: %v", err)
			}
			if tt.want == "" {
				if got != nil {
					t.Fatalf("SignatureHelp = %q, want none", got.Label)
				}
				return
			}
			if got == nil {
				t.Fatalf("SignatureHelp = none, want %q", tt.want)
			}
			if got.Label != tt.want || got.ActiveParam != tt.active {
				t.Errorf("SignatureHelp = %q parameter %d, want %q parameter %d", got.Label, got.ActiveParam, tt.want, tt.active)
			}
			if tt.params != nil && !slices.Equal(got.Params, tt.params) {
				t.Errorf("SignatureHelp parameters = %q, want %q", got.Params, tt.params)
			}
			if !strings.Contains(got.Doc, tt.doc) {
				t.Errorf("SignatureHelp documentation = %q, want %q", got.Doc, tt.doc)
			}
		})
	}
}
