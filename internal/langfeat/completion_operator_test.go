package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestCompletion_Operators checks which operators are written with an item:
// none that is there already, and no "..." where the slice cannot be spread.
func TestCompletion_Operators(t *testing.T) {
	const (
		join  = scHeader + "func join(sep string, parts ...string) {}\n\n"
		shape = scHeader + "type shape interface{ area() }\n\ntype square struct{}\n\nfunc (*square) area() {}\n\n"
	)
	tests := []struct {
		name  string
		src   string
		label string
		want  string
	}{
		{
			name:  "a last argument spreads",
			src:   join + "func f(names []string) {\n\tjoin(\",\", nam<>)\n}\n",
			label: "names",
			want:  "names...",
		},
		{
			name:  "an argument with another after it does not",
			src:   join + "func f(names []string) {\n\tjoin(\",\", nam<>, \"z\")\n}\n",
			label: "names",
			want:  "names[${1:}]",
		},
		{
			name:  "a later argument does not",
			src:   join + "func f(names []string) {\n\tjoin(\",\", \"a\", nam<>)\n}\n",
			label: "names",
			want:  "names[${1:}]",
		},
		{
			name:  "a type needing a pointer takes the operator",
			src:   shape + "func f() {\n\t_ = []shape{squ<>{}}\n}\n",
			label: "square",
			want:  "&square",
		},
		{
			name:  "a literal already addressed takes none",
			src:   shape + "func f() {\n\t_ = []shape{&squ<>{}}\n}\n",
			label: "square",
			want:  "square",
		},
		{
			name:  "a call behind a dereference takes no other",
			src:   scHeader + "type ref struct{}\n\nfunc newRef() *ref { return nil }\n\nfunc f() {\n\t_ = []ref{*new<>()}\n}\n",
			label: "newRef",
			want:  "newRef",
		},
	}
	for i := range tests {
		tc := &tests[i]
		t.Run(tc.name, func(t *testing.T) {
			list := newCompletionFixture(t, tc.src).complete(t, langfeat.CompletionOptions{Snippets: true})
			item, ok := findItem(list, tc.label)
			if !ok {
				t.Fatalf("missing %q in %q", tc.label, completionLabels(list))
			}
			got := item.InsertText
			if got == "" {
				got = item.Label
			}
			if got != tc.want || len(item.AdditionalTextEdits) > 0 {
				t.Errorf("%q inserts %q with %v, want %q alone", tc.label, got, item.AdditionalTextEdits, tc.want)
			}
		})
	}
}
