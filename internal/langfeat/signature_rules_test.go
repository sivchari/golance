package langfeat_test

import (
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

`
	tests := []struct {
		name     string
		body     string
		inString bool
		want     string
		active   int
	}{
		{name: "the called function's name", body: "targetOuter(target|Inner(1), 2)", want: "targetInner(c int) int", active: -1},
		{name: "its own name is its call", body: "target|Outer(1, 2)", want: "targetOuter(a int, b int)", active: -1},
		{name: "a function passed as a value", body: "f := target|Inner\n\t_ = f", want: "targetInner(c int) int", active: -1},
		{name: "among the arguments", body: "targetOuter(1, |2)", want: "targetOuter(a int, b int)", active: 1},
		{name: "no parameter to mark", body: "targetNone(|)", want: "targetNone()", active: -1},
		{name: "inside a composite literal", body: "targetOuter(len([]int{|1}), 2)"},
		{name: "inside a string", body: "println(\"a|b\")"},
		{name: "inside a string, help already showing", body: "println(\"a|b\")", inString: true, want: "println(args ...Type)"},
		{name: "a conversion", body: "_ = target|Func(nil)"},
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
		})
	}
}
