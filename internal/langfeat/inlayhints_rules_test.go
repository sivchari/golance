package langfeat_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// TestInlayHints_Labels pins gopls's hints, in "line:col label" form with
// 1-based byte columns, "<" and ">" for padding.
func TestInlayHints_Labels(t *testing.T) {
	tests := []struct {
		name string
		kind langfeat.HintKind
		src  string
		want []string
	}{
		{
			name: "short variable declaration, blank and reused names included",
			kind: langfeat.AssignVariableTypes,
			src:  "func rules() {\n\tx, _ := two()\n\tx, y := two()\n\t_, _ = x, y\n}\n\nfunc two() (int, string) { return 0, \"\" }\n",
			want: []string{"4:3 <int", "4:6 <string", "5:3 <int", "5:6 <string"},
		},
		{
			name: "var declarations without a type, at any level",
			kind: langfeat.AssignVariableTypes,
			src:  "var rulesA, rulesB = 1, \"s\"\n\nvar rulesC int = 1\n\nfunc rules() {\n\tvar d = true\n\t_ = d\n}\n",
			want: []string{"3:11 <int", "3:19 <string", "8:7 <bool"},
		},
		{
			name: "range variables",
			kind: langfeat.RangeVariableTypes,
			src:  "func rules(m map[string]int) {\n\tfor k, v := range m {\n\t\t_, _ = k, v\n\t}\n}\n",
			want: []string{"4:7 <string", "4:10 <int"},
		},
		{
			name: "packages go by the names the file imports them under",
			kind: langfeat.AssignVariableTypes,
			src:  "import td \"example.com/langfeatmod/typedefdep\"\n\nfunc rules() {\n\tr := []*td.Remote{}\n\t_ = r\n}\n",
			want: []string{"6:3 <[]*td.Remote"},
		},
		{
			name: "its own package's types are unqualified, another's go by the package name",
			kind: langfeat.AssignVariableTypes,
			src:  "import \"example.com/langfeatmod/typedefdep\"\n\ntype rulesLocal struct{}\n\nfunc rules() {\n\tl, r := rulesLocal{}, typedefdep.Remote{}\n\t_, _ = l, r\n}\n",
			want: []string{"8:3 <rulesLocal", "8:6 <typedefdep.Remote"},
		},
		{
			name: "a dot import needs no qualifier",
			kind: langfeat.AssignVariableTypes,
			src:  "import . \"example.com/langfeatmod/typedefdep\"\n\nfunc rules() {\n\tr := Remote{}\n\t_ = r\n}\n",
			want: []string{"6:3 <Remote"},
		},
		{
			name: "a long label is cut",
			kind: langfeat.AssignVariableTypes,
			src:  "func rules() {\n\tr := map[string]map[string][]map[int]string{}\n\t_ = r\n}\n",
			want: []string{"4:3 <map[string]map[string][]map[..."},
		},
		{
			name: "the type arguments not written",
			kind: langfeat.FunctionTypeParameters,
			src:  "func rulesPair[K, V any](K, V) {}\n\nfunc rules() {\n\trulesPair(1, 2)\n\trulesPair[int](1, \"\")\n}\n",
			want: []string{"6:11 [int, int]", "7:15 , string"},
		},
		{
			name: "unkeyed fields are named",
			kind: langfeat.CompositeLiteralFields,
			src:  "type rulesInner struct{ A, B int }\n\ntype rulesOuter struct{ rulesInner }\n\nvar _ = rulesInner{1, 2}\n",
			want: []string{"7:20 A:>", "7:23 B:>"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package inlay\n\n" + tt.src
			reader := overlay.New()
			cp, path := newCheckedPackageOverlay(t, reader, "inlay", "rules.go", src)
			hints, err := langfeat.InlayHints(cp, path, 0, len(src), map[langfeat.HintKind]bool{tt.kind: true})
			if err != nil {
				t.Fatalf("InlayHints: %v", err)
			}
			render := langfeat.RenderType
			if tt.kind == langfeat.CompositeLiteralFields {
				render = langfeat.RenderParameter
			}
			var got []string
			for _, h := range hints {
				if h.Render != render {
					t.Errorf("hint %q renders as %v, want %v", h.Label, h.Render, render)
				}
				line, col := lineCol([]byte(src), h.Offset)
				pad := func(on bool, s string) string {
					if on {
						return s
					}
					return ""
				}
				got = append(got, fmt.Sprintf("%d:%d %s%s%s", line, col, pad(h.PaddingLeft, "<"), h.Label, pad(h.PaddingRight, ">")))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("InlayHints = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInlayHints_CompositeLiteralFieldsInsert(t *testing.T) {
	const src = "package inlay\n\ntype insertPoint struct{ X, Y int }\n\nvar _ = insertPoint{1, 2}\n"
	reader := overlay.New()
	cp, path := newCheckedPackageOverlay(t, reader, "inlay", "insert.go", src)
	hints, err := langfeat.InlayHints(cp, path, 0, len(src), map[langfeat.HintKind]bool{langfeat.CompositeLiteralFields: true})
	if err != nil {
		t.Fatalf("InlayHints: %v", err)
	}
	if len(hints) != 2 {
		t.Fatalf("InlayHints = %+v, want one hint a field", hints)
	}
	// Accepting either hint keys the whole literal: keyed and unkeyed
	// fields cannot be mixed.
	for _, h := range hints {
		var got []string
		for _, in := range h.Inserts {
			got = append(got, src[in.Offset:in.Offset+1]+" "+in.Text)
		}
		if want := "1 X:, 2 Y:"; strings.Join(got, ", ") != want {
			t.Errorf("hint %q inserts %q, want %q", h.Label, got, want)
		}
	}
}
