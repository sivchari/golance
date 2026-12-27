package langfeat_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// TestTypeDefinitions_Types pins the types gopls goes to from a position,
// marked "|": their names, taken from the line each result points at.
func TestTypeDefinitions_Types(t *testing.T) {
	const decls = `package typedef

type defsA struct{}

type defsB int

type defsC interface{ M() }

func defsMake() (defsA, *defsB, []defsC) { return defsA{}, nil, nil }

func defsNone() {}

`
	tests := []struct {
		name string
		body string
		want []string
	}{
		{name: "a variable where it is declared", body: "var |l defsA\n\t_ = l", want: []string{"defsA"}},
		{name: "a variable of a pointer type", body: "var |p *defsB\n\t_ = p", want: []string{"defsB"}},
		{name: "no expression", body: "|"},
		{name: "every result of a function", body: "defs|Make()", want: []string{"defsA", "defsB", "defsC"}},
		{name: "every value of a call", body: "defsMake(|)", want: []string{"defsA", "defsB", "defsC"}},
		{name: "a function without results", body: "defs|None()"},
		{name: "a map has no one type", body: "var m map[defsB]defsA\n\t_ = |m"},
		{name: "a channel of a slice", body: "var c chan []*defsA\n\t_ = |c", want: []string{"defsA"}},
		{name: "a composite literal's braces", body: "_ = []defsA{|}", want: []string{"defsA"}},
		{name: "a type switch's variable", body: "var x defsC\n\tswitch v|v := x.(type) {\n\tdefault:\n\t\t_ = vv\n\t}", want: []string{"defsC"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := decls + "func defsUse() {\n\t" + tt.body + "\n}\n"
			offset := strings.Index(src, "|")
			src = src[:offset] + src[offset+1:]
			reader := overlay.New()
			cp, path := newCheckedPackageOverlay(t, reader, "typedef", "defs.go", src)
			infos, err := langfeat.TypeDefinitions(cp, path, offset)
			if err != nil {
				t.Fatalf("TypeDefinitions: %v", err)
			}
			var got []string
			for _, info := range infos {
				if info.SameFile != path {
					t.Fatalf("TypeDefinitions = %+v, want declarations of %s", info, path)
				}
				got = append(got, src[info.Range.StartOffset:info.Range.EndOffset])
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("TypeDefinitions = %q, want %q", got, tt.want)
			}
		})
	}
}
