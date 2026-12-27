package langfeat_test

import (
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestCompletion_OnlyWhatCompiles checks that accepting an item does not
// break the code, and that what could only do so is not offered.
func TestCompletion_OnlyWhatCompiles(t *testing.T) {
	tests := []struct {
		name, src, label string
		want             string // the line of the cursor once accepted, "" if the label is not offered
	}{
		{
			name:  "what only test files declare",
			src:   scHeader + "func f() {\n\tonlyT<>\n}\n",
			label: "onlyTests",
		},
		{
			name:  "a slice before another variadic argument is not spread",
			src:   scHeader + "func join(sep string, parts ...string) {}\n\nfunc f(names []string) {\n\tjoin(\",\", nam<>, \"z\")\n}\n",
			label: "names",
			want:  `join(",", names, "z")`,
		},
		{
			name:  "a literal already addressed takes no second operator",
			src:   scHeader + "type shape interface{ area() }\n\ntype square struct{}\n\nfunc (*square) area() {}\n\nfunc f() {\n\t_ = []shape{&squ<>{}}\n}\n",
			label: "square",
			want:  "_ = []shape{&square{}}",
		},
		{
			name:  "a type after a star takes no second one",
			src:   scHeader + "type zzNamer interface{ Name() string }\n\ntype zzImpl struct{}\n\nfunc (*zzImpl) Name() string { return \"\" }\n\nfunc f(x zzNamer) {\n\t_ = x.(*zz<>)\n}\n",
			label: "zzImpl",
			want:  "_ = x.(*zzImpl)",
		},
		{
			name:  "a statement snippet is not offered inside an expression",
			src:   scHeader + "func f(zzCount int) {\n\t_ = zzCount.pri<>\n}\n",
			label: "print!",
		},
		{
			name:  "nothing is appended on the left of an append over several lines",
			src:   scHeader + "var zzTypes []int\n\nfunc init() {\n\tzz<>Types = append(zzTypes,\n\t\t1,\n\t)\n}\n",
			label: "zzTypes = append(zzTypes, )",
		},
		{
			name:  "only types are offered for the type of a literal over several lines",
			src:   scHeader + "func g(any) {}\n\nfunc f() {\n\tg(&dep.<>Config{\n\t\tName: \"\",\n\t})\n}\n",
			label: "NewConfig",
		},
		{
			name:  "only types are offered for the package of a type on a function literal's line",
			src:   scHeader + "var depth int\n\nfunc g(func(*dep.Config)) {}\n\nfunc f() {\n\tg(func(c *de<>p.Config) {\n\t})\n}\n",
			label: "depth",
		},
		{
			name:  "a slice before an argument on a later line is not spread",
			src:   scHeader + "func join(sep string, parts ...string) {}\n\nfunc f(names []string) {\n\tjoin(\",\", nam<>,\n\t\t\"z\")\n}\n",
			label: "names",
			want:  `join(",", names,`,
		},
		{
			name:  "a call left open is closed though the call around it opens a line above",
			src:   scHeader + "func g(string, string) {}\n\nfunc join(sep string, parts ...string) string { return sep }\n\nfunc f(names []string, other string) {\n\tg(\n\t\tjoin(\",\", nam<>\n\t\tother,\n\t)\n}\n",
			label: "names",
			want:  `join(",", names...`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCompletionFixture(t, tt.src)
			list := f.complete(t, langfeat.CompletionOptions{Snippets: true, Postfix: true})
			item, ok := findItem(list, tt.label)
			got := ""
			if ok {
				before, _, marked := strings.Cut(tt.src, cursorMarker)
				if !marked {
					t.Fatalf("no %s in %q", cursorMarker, tt.src)
				}
				line := strings.Count(before, "\n")
				got = strings.TrimSpace(strings.Split(f.accept(list, &item), "\n")[line])
			}
			// An accepted item may leave the line blank, so ask whether it
			// was offered at all.
			if ok != (tt.want != "") || got != tt.want {
				t.Errorf("%q offered = %v giving the line %q, want %q", tt.label, ok, got, tt.want)
			}
		})
	}
}
