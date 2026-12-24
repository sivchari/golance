package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestCompletion_Incomplete checks that a list is marked incomplete exactly
// when typing more could reveal a candidate it lacks, since a client filters
// a complete list itself and never asks again.
func TestCompletion_Incomplete(t *testing.T) {
	const decls = "package sc\n\ntype box struct {\n\tsize int\n}\n\ntype bag struct {\n\titems []int\n}\n\n"
	cases := []struct {
		name, src string
		want      bool
	}{
		// Unimported packages are looked up only once something is typed.
		{"nothing typed", "func f() {\n\t<>\n}\n", true},
		{"nothing typed as a value", "func f() {\n\tvar n int = <>\n\t_ = n\n}\n", true},
		{"a name typed", "func f(n int) {\n\t_ = n<>\n}\n", false},
		{"members", "func f(b box) {\n\t_ = b.<>\n}\n", false},
		{"members as a statement", "func f(b box) {\n\tb.<>\n}\n", false},
		{"labels", "func f() {\nouter:\n\tfor {\n\t\tbreak <>\n\t}\n}\n", false},
		// "xs = append(xs, )" is offered for the leading slice, once it is
		// named in part.
		{"a slice member before its append", "func f(b bag) {\n\tb.<>\n}\n", true},
		{"two slices", "func f(alpha, also []int) {\n\tal<>\n}\n", true},
		{"the only slice, its append offered", "func f(alpha []int) {\n\talp<>\n}\n", false},
		// A name not yet matching anything may grow into one that does.
		{"a name being declared", "func f() {\n\ter<> := 1\n}\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list := newCompletionFixture(t, decls+tc.src).complete(t, snippetOpts)
			if list.IsIncomplete != tc.want {
				t.Errorf("IsIncomplete = %v, want %v; candidates %v", list.IsIncomplete, tc.want, completionLabels(list)[:min(len(list.Items), 8)])
			}
		})
	}
}

// TestCompletion_WithoutPlaceholders checks the snippets written when the
// client did not ask for placeholders: empty tab stops, as gopls writes them.
func TestCompletion_WithoutPlaceholders(t *testing.T) {
	opts := langfeat.CompletionOptions{Snippets: true, Postfix: true}
	runAcceptCases(t, []acceptCase{
		{
			name:  "call",
			src:   scHeader + "func f() {\n\ttakesC<>\n}\n",
			label: "takesContext",
			want:  "takesContext(${1:})\n",
			opts:  opts,
		},
		{
			name:  "type arguments nothing infers",
			src:   scHeader + "func convert[T, U any](n int) (t T, u U) { return }\n\nfunc f() {\n\tconve<>\n}\n",
			label: "convert",
			want:  "convert[${1:}](${2:})\n",
			opts:  opts,
		},
		{
			name:  "make",
			src:   scHeader + "func f() {\n\tvar xs []int = mak<>\n\t_ = xs\n}\n",
			label: "make([]int, 0)",
			want:  "make([]int, ${1:})",
			opts:  opts,
		},
		{
			name:  "postfix loop variable",
			src:   scHeader + "func f(items []string) {\n\titems.for<>\n}\n",
			label: "for!",
			want:  "\tfor ${1:} := range items {\n\t${2:}\n}\n",
			opts:  opts,
		},
		{
			name:  "postfix default argument",
			src:   scHeader + "func f(line string) {\n\tline.spl<>\n}\n",
			label: "split!",
			want:  "strings.Split(line, \"${1:}\")",
			opts:  opts,
		},
	})
}
