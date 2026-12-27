package langfeat_test

import (
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

const hoverDeclSource = `package hover

import (
	str "strings"
	. "time"
)

// Size is how many fit.
const Size = 2 * 8

const name = "xy"

const pause = 3 * Second

type Holder struct {
	*str.Builder
	Wait  Duration ` + "`json:\"wait\"`" + ` // how long
	count int
}

// Grow grows the holder.
func (h *Holder) Grow(n int) {}

// Use uses things.
func Use(b *str.Builder) {
	local := 1
	_ = local
	_ = b
}
`

func TestHover_Declarations(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackageOverlay(t, reader, "hover", "hover.go", hoverDeclSource)

	tests := []struct {
		name          string
		before, ident string // the identifier hovered and what precedes it
		signature     string
		doc           string
		methods       string
	}{
		{
			name: "constant with an expression", before: "const ", ident: "Size",
			signature: "const Size untyped int = 2 * 8 // 16", doc: "Size is how many fit.\n",
		},
		{
			name: "string constant", before: "const ", ident: "name",
			signature: `const name untyped string = "xy"`,
		},
		{
			name: "duration constant", before: "const ", ident: "pause",
			signature: "const pause Duration = 3 * Second // 3s",
		},
		{
			name: "local variable has no doc", before: "\t_ = ", ident: "local",
			signature: "var local int",
		},
		{
			name: "parameter named as imported", before: "func Use(", ident: "b",
			signature: "var b *str.Builder",
		},
		{
			name: "dot import", before: "Wait  ", ident: "Duration",
			signature: "type Duration int64",
		},
		{
			name: "struct as written", before: "type ", ident: "Holder",
			signature: "type Holder struct {\n\t*str.Builder\n\tWait  Duration `json:\"wait\"` // how long\n\tcount int\n}",
			methods:   "func (h *Holder) Grow(n int)",
		},
		{
			name: "method", before: "func (h *Holder) ", ident: "Grow",
			signature: "func (h *Holder) Grow(n int)", doc: "Grow grows the holder.\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			offset := mustIndex(t, []byte(hoverDeclSource), tt.before+tt.ident) + len(tt.before)
			got, err := langfeat.Hover(cp, path, offset)
			if err != nil || got == nil {
				t.Fatalf("Hover = %v, %v", got, err)
			}
			if got.Signature != tt.signature {
				t.Errorf("Signature = %q, want %q", got.Signature, tt.signature)
			}
			if got.Doc != tt.doc {
				t.Errorf("Doc = %q, want %q", got.Doc, tt.doc)
			}
			if tt.methods != "" && !strings.Contains(got.Methods, tt.methods) {
				t.Errorf("Methods = %q, want it to contain %q", got.Methods, tt.methods)
			}
		})
	}
}
