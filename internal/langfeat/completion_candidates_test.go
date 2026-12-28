package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

const scHeader = "package sc\n\nimport (\n\t\"context\"\n\t\"strings\"\n\t\"time\"\n\n\t\"example.com/completionmod/dep\"\n)\n\nvar (\n\t_ context.Context\n\t_ = strings.ToUpper\n\t_ time.Duration\n\t_ dep.Color\n)\n\n"

func TestCompletion_CandidateSets(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:   "exported only across packages",
			src:    scHeader + "func f(c *dep.Config) {\n\tc.<>\n}\n",
			want:   []string{"Name", "Timeout", "Validate"},
			absent: []string{"secret", "reset"},
		},
		{
			name:   "package members are exported only",
			src:    scHeader + "func f() {\n\tdep.<>\n}\n",
			want:   []string{"Color", "NewConfig", "Red"},
			absent: []string{"hidden"},
		},
		{
			name:   "promoted fields and methods",
			src:    scHeader + "func f(o Outer) {\n\to.<>\n}\n",
			want:   []string{"ID", "Label", "Depth", "leaf", "Promoted", "PtrPromoted", "Inner", "Config", "Name", "Validate"},
			absent: []string{"secret", "reset"},
		},
		{
			name:   "non-addressable receiver has no pointer methods",
			src:    scHeader + "func newInner() Inner { return Inner{} }\n\nfunc f() {\n\tnewInner().<>\n}\n",
			want:   []string{"Promoted", "Depth"},
			absent: []string{"PtrPromoted"},
		},
		{
			name:   "method expression offers methods only",
			src:    scHeader + "func f() {\n\t_ = Inner.<>\n}\n",
			want:   []string{"Promoted"},
			absent: []string{"Depth", "leaf"},
		},
		{
			name:   "locals declared before the cursor only",
			src:    scHeader + "func f() {\n\tbefore := 1\n\t<>\n\tafter := 2\n\t_, _ = before, after\n}\n",
			want:   []string{"before"},
			absent: []string{"after"},
		},
		{
			name:   "a declaration's own name is not offered on its right side",
			src:    scHeader + "func f() {\n\tvalueA := 1\n\tvalueB := val<>\n\t_ = valueA\n}\n",
			want:   []string{"valueA"},
			absent: []string{"valueB"},
		},
		{
			name:   "no candidates for a new name",
			src:    scHeader + "func f() {\n\ttotal := 1\n\t_ = total\n}\n\nfunc to<>() {}\n",
			absent: []string{"total", "takesContext"},
		},
		{
			name:   "nothing inside a comment",
			src:    scHeader + "func f() {\n\t// Ser<>\n}\n",
			absent: []string{"Server"},
		},
		{
			name:   "nothing inside a string",
			src:    scHeader + "func f() {\n\t_ = \"Ser<>\"\n}\n",
			absent: []string{"Server"},
		},
		{
			name:   "struct literal field names",
			src:    scHeader + "func f() {\n\t_ = Outer{<>}\n}\n",
			first:  []string{"Inner", "Config", "ID", "Label"},
			absent: []string{"secret"},
		},
		{
			name:   "set struct literal fields are excluded",
			src:    scHeader + "func f() {\n\t_ = Outer{ID: 1, <>}\n}\n",
			want:   []string{"Label", "Inner"},
			absent: []string{"ID", "f", "takesContext"},
		},
		{
			name:   "exported struct literal fields only across packages",
			src:    scHeader + "func f() {\n\t_ = dep.Config{<>}\n}\n",
			want:   []string{"Name", "Timeout"},
			absent: []string{"secret"},
		},
		{
			name:  "struct literal value",
			src:   scHeader + "func f(id int, name string) {\n\t_ = Outer{ID: <>}\n}\n",
			first: []string{"id"},
		},
		{
			name:  "switch case constants of the tag type",
			src:   scHeader + "func f(l Level) {\n\tswitch l {\n\tcase LevelDebug:\n\tcase <>:\n\t}\n}\n",
			first: []string{"LevelError", "LevelInfo"},
		},
		{
			name: "switch case constants of another package",
			src:  scHeader + "func f(c dep.Color) {\n\tswitch c {\n\tcase <>:\n\t}\n}\n",
			want: []string{"dep.Red", "dep.Green", "dep.Blue"},
		},
		{
			name:   "break labels",
			src:    scHeader + "func f() {\nouter:\n\tfor {\n\t\tbreak <>\n\t}\n}\n",
			want:   []string{"outer"},
			absent: []string{"f", "int"},
		},
		{
			name:   "continue only offers loop labels",
			src:    scHeader + "func f(x int) {\nloop:\n\tfor {\n\tsw:\n\t\tswitch x {\n\t\tcase 1:\n\t\t\tcontinue <>\n\t\t}\n\t\t_ = 0\n\t}\n}\n",
			want:   []string{"loop"},
			absent: []string{"sw"},
		},
		{
			name: "goto labels",
			src:  scHeader + "func f() {\nstart:\n\tgoto <>\n}\n",
			want: []string{"start"},
		},
		{
			name:   "type position offers types and packages",
			src:    scHeader + "func f(x int) {\n\tvar y <>\n}\n",
			want:   []string{"Level", "Outer", "int", "string", "dep", "time", "Shape"},
			absent: []string{"f", "x", "takesContext", "LevelDebug", "true", "len"},
		},
		{
			name:   "parameter type position",
			src:    scHeader + "func f(v Lev<>) {}\n",
			want:   []string{"Level"},
			absent: []string{"LevelDebug"},
		},
		{
			name:   "package member in a type position",
			src:    scHeader + "func f(v dep.<>) {}\n",
			want:   []string{"Color", "Config"},
			absent: []string{"Red", "NewConfig"},
		},
		{
			name:   "make offers composite kinds",
			src:    scHeader + "type ids []int\n\ntype set map[int]bool\n\nfunc f() {\n\t_ = make(<>)\n}\n",
			want:   []string{"ids", "set"},
			absent: []string{"Outer", "f"},
		},
		{
			name:  "new expects a type",
			src:   scHeader + "func f() {\n\tvar p *Level = new(<>)\n\t_ = p\n}\n",
			first: []string{"Level"},
		},
	})
}

// Before the dot of a selector the cursor names what is selected from, so it
// is a package that is looked up there, not a member of one.
func TestUnimported_BeforeTheDot(t *testing.T) {
	for _, src := range []string{
		"package sc\n\nimport \"fmt\"\n\nfunc f() {\n\tfm<>t.Println()\n}\n",
		"package sc\n\nfunc f() {\n\tstrco<>.Itoa(1)\n}\n",
		"package sc\n\ntype pair struct{ n int }\n\nfunc mk(int) pair { return pair{} }\n\nfunc f() {\n\t_ = mk(strco<>).n\n}\n",
	} {
		f := newCompletionFixture(t, src)
		uctx, ok := langfeat.Unimported(f.cp, f.text, f.path, f.offset)
		if !ok || uctx.Selector != "" || uctx.Prefix == "" {
			t.Errorf("Unimported in %q = %+v, %v; want a lookup of package names", src, uctx, ok)
		}
	}
}

// TestUnimported_UndeclaredSelectorBase checks that only a selector base
// naming nothing is looked up as an unimported package, whatever type the
// Go release records for it, and that completion itself offers no member of
// either base: the server adds the package's from the workspace.
func TestUnimported_UndeclaredSelectorBase(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{"undeclared", "package sc\n\nfunc f() {\n\tstrconv.It<>\n}\n", "strconv"},
		{"variable of an undefined type", "package sc\n\nfunc f() {\n\tvar strconv Undefined\n\tstrconv.It<>\n}\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCompletionFixture(t, tc.src)
			uctx, ok := langfeat.Unimported(f.cp, f.text, f.path, f.offset)
			if ok != (tc.want != "") || uctx.Selector != tc.want {
				t.Errorf("Unimported = %+v, %v; want selector %q", uctx, ok, tc.want)
			}
			if got := completionLabels(f.complete(t, langfeat.CompletionOptions{})); len(got) != 0 {
				t.Errorf("completion = %q, want none", got)
			}
		})
	}
}
