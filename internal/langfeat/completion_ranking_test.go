package langfeat_test

import (
	"go/types"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

func TestCompletion_ExpectedType(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:  "assignment",
			src:   scHeader + "func f(avalue string, bvalue int) {\n\tvar n int\n\tn = <>\n\t_ = n\n}\n",
			first: []string{"bvalue"},
		},
		{
			name:  "call argument",
			src:   scHeader + "func f(aaa int, ctx context.Context) {\n\ttakesContext(<>)\n}\n",
			first: []string{"ctx"},
		},
		{
			name:  "second call argument",
			src:   scHeader + "func f(aaa string, num int, ctx context.Context) {\n\ttakesContext(ctx, <>)\n}\n",
			first: []string{"num"},
		},
		{
			name:  "variadic argument",
			src:   scHeader + "func f(anum int, word string) {\n\ttakesStrings(\",\", word, <>)\n}\n",
			first: []string{"word"},
		},
		{
			name:  "variadic slice",
			src:   scHeader + "func f(anum int, words []string) {\n\ttakesStrings(\",\", wo<>)\n}\n",
			first: []string{"words"},
		},
		{
			name:  "generic argument inferred from another argument",
			src:   scHeader + "func f(anum int, words []string, word string) {\n\t_ = genericFirst(words, <>)\n}\n",
			first: []string{"word"},
		},
		{
			name:  "generic argument inferred from the result",
			src:   scHeader + "func f(anum []int, words []string) {\n\tvar s string = genericFirst(<>)\n\t_ = s\n}\n",
			first: []string{"words"},
		},
		{
			name:  "return",
			src:   scHeader + "func f(anum int, name string) (string, error) {\n\tvar err error\n\treturn <>\n}\n",
			first: []string{"name"},
		},
		{
			name:  "second return value",
			src:   scHeader + "func f(anum int) (string, error) {\n\tvar fail error\n\treturn \"\", <>\n}\n",
			first: []string{"fail"},
		},
		{
			name:  "composite literal element",
			src:   scHeader + "func f(anum int, name string) {\n\t_ = []string{<>}\n}\n",
			first: []string{"name"},
		},
		{
			name:  "map value",
			src:   scHeader + "func f(anum int, name string) {\n\t_ = map[int]string{1: <>}\n}\n",
			first: []string{"name"},
		},
		{
			name:  "binary operand",
			src:   scHeader + "func f(anum int, name string) {\n\t_ = name == <>\n}\n",
			first: []string{"name"},
		},
		{
			name:  "channel send",
			src:   scHeader + "func f(anum int, name string, ch chan string) {\n\tch <- <>\n}\n",
			first: []string{"name"},
		},
		{
			name:  "range",
			src:   scHeader + "func f(anum bool, items []string) {\n\tfor range <> {\n\t}\n}\n",
			first: []string{"items"},
		},
		{
			name:  "if condition",
			src:   scHeader + "func f(anum int, ready bool) {\n\tif <> {\n\t}\n}\n",
			first: []string{"ready"},
		},
		{
			name:  "for condition",
			src:   scHeader + "func f(anum int, ready bool) {\n\tfor <> {\n\t}\n}\n",
			first: []string{"ready"},
		},
		{
			name:  "index of a map",
			src:   scHeader + "func f(anum int, name string, m map[string]int) {\n\t_ = m[<>]\n}\n",
			first: []string{"name"},
		},
		{
			name:  "function result matches",
			src:   scHeader + "func f(anum int) {\n\tvar s Shape = <>\n\t_ = s\n}\n",
			first: []string{"newShape"},
		},
		{
			name:  "selector member matching the type",
			src:   scHeader + "func f(o Outer) {\n\tvar s string = o.<>\n\t_ = s\n}\n",
			first: []string{"leaf", "Label"}, // an unexported name ranks higher
		},
		{
			name:  "address of a local for a pointer parameter",
			src:   scHeader + "func use(p *Outer) {}\n\nfunc f(anum int) {\n\tvar out Outer\n\tuse(o<>)\n}\n",
			first: []string{"out"},
		},
		{
			name: "nil for a pointer",
			src:  scHeader + "func f(anum int) *Outer {\n\treturn n<>\n}\n",
			want: []string{"nil"},
		},
		{
			name:  "closer scope first",
			src:   scHeader + "var itemGlobal int\n\nfunc f(itemParam int) {\n\t{\n\t\titemLocal := 1\n\t\t_ = item<>\n\t\t_ = itemLocal\n\t}\n}\n",
			first: []string{"itemLocal", "itemParam", "itemGlobal"},
		},
		{
			name:  "parameter name affinity",
			src:   scHeader + "func use(limit int) {}\n\nfunc f(count, limit int) {\n\tuse(<>)\n}\n",
			first: []string{"limit"},
		},
	})
}

func TestCompletion_DeprecatedLast(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"// thingOld is old.\n//\n// Deprecated: use thingNew.\nfunc thingOld() {}\n\nfunc thingNew() {}\n\nfunc f() {\n\tthing<>\n}\n")
	list := f.complete(t, langfeat.CompletionOptions{})
	want := []string{"thingNew", "time.Hour.String", "time.Thursday.String", "time.Hour.Abs().String", "thingOld"}
	if got := completionLabels(list); !slices.Equal(got, want) {
		t.Fatalf("labels = %q, want %q", got, want)
	}
	if !list.Items[len(want)-1].Deprecated {
		t.Errorf("thingOld not marked deprecated")
	}
}

// TestCompletion_DeprecationOfDeepCandidates asserts that a deprecated deep
// candidate still ranks lower, and that only those that could be offered are
// asked about: telling means reading their package.
func TestCompletion_DeprecationOfDeepCandidates(t *testing.T) {
	complete := func(t *testing.T, typed string) (labels []string, asked map[string]bool) {
		t.Helper()
		f := newCompletionFixture(t, scHeader+"func f() {\n\tvar addr string = "+typed+"<>\n}\n")
		asked = map[string]bool{}
		list := f.complete(t, langfeat.CompletionOptions{Deprecated: func(obj types.Object) bool {
			name := obj.Pkg().Path() + "." + obj.Name()
			asked[name] = true
			return name == "strings.Clone"
		}})
		return completionLabels(list), asked
	}

	got, _ := complete(t, "")
	if slices.Contains(got, "strings.Clone") || !slices.Contains(got, "strings.Join") {
		t.Errorf("labels = %q, want strings.Join offered in place of the deprecated strings.Clone", got)
	}
	// "pp" is in ToUpper, but does not match it.
	got, asked := complete(t, "pp")
	if slices.Contains(got, "strings.ToUpper") || asked["strings.ToUpper"] {
		t.Errorf("labels = %q, asked about strings.ToUpper = %v, want neither", got, asked["strings.ToUpper"])
	}
}

func TestCompletion_DeprecatedForeign(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"func f() {\n\tdep.<>\n}\n")
	list := f.complete(t, langfeat.CompletionOptions{
		Deprecated: func(obj types.Object) bool { return obj.Name() == "Old" },
	})
	labels := completionLabels(list)
	if len(labels) == 0 || labels[len(labels)-1] != "Old" {
		t.Errorf("labels = %q, want Old last", labels)
	}
}

func TestCompletion_SortTextAndPreselect(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"func f(anum int, name string) string {\n\treturn <>\n}\n")
	list := f.complete(t, langfeat.CompletionOptions{})
	for i := 1; i < len(list.Items); i++ {
		if list.Items[i-1].SortText >= list.Items[i].SortText {
			t.Fatalf("SortText not increasing at %d: %q >= %q", i, list.Items[i-1].SortText, list.Items[i].SortText)
		}
	}
	if !list.Items[0].Preselect {
		t.Errorf("top item %q is not preselected", list.Items[0].Label)
	}
	for _, it := range list.Items[1:] {
		if it.Preselect {
			t.Errorf("%q is preselected besides the top item", it.Label)
		}
	}
	again := f.complete(t, langfeat.CompletionOptions{})
	if !slices.Equal(completionLabels(list), completionLabels(again)) {
		t.Errorf("order is not deterministic:\n%q\n%q", completionLabels(list), completionLabels(again))
	}
}

func TestCompletion_Fuzzy(t *testing.T) {
	decls := "func f(workspaceReady, workspace, workspaceSymbols int) {\n\tvar HTTPServer, newHandlerSet int\n"
	runCompletionCases(t, []completionCase{
		{
			name: "subsequence over camel humps",
			src:  scHeader + decls + "\t_ = wsR<>\n}\n",
			want: []string{"workspaceReady"},
		},
		{
			name: "acronym",
			src:  scHeader + decls + "\t_ = nhs<>\n}\n",
			want: []string{"newHandlerSet"},
		},
		{
			name: "case insensitive",
			src:  scHeader + decls + "\t_ = http<>\n}\n",
			want: []string{"HTTPServer"},
		},
		{
			name:  "prefix beats fuzzy",
			src:   scHeader + "func f(set, sliceEnd int) {\n\t_ = se<>\n}\n",
			first: []string{"set"},
		},
		{
			name: "a long enough match may start inside a word",
			src:  scHeader + decls + "\t_ = orks<>\n}\n",
			want: []string{"workspace", "workspaceReady"},
		},
		{
			name: "selector member in another case",
			src:  scHeader + "func f(c *dep.Config) {\n\tc.vali<>\n}\n",
			want: []string{"Validate"},
		},
		{
			name:   "scattered letters of a selector member",
			src:    scHeader + "func f(c *dep.Config) {\n\tc.vld<>\n}\n",
			absent: []string{"Validate"},
		},
	})
}

func TestResolveCompletionDoc_Labels(t *testing.T) {
	cases := []struct {
		name, src, label string
		// want is in the doc; empty if the label names no candidate.
		want string
	}{
		{
			name:  "deep candidate",
			src:   "package sc\n\nfunc f(l *Logger) {\n\tvar p string = <>\n}\n",
			label: "l.Prefix",
			want:  "Prefix returns the prefix.",
		},
		{
			// The imports' functions take the three deep candidates.
			name:  "deep candidate behind imports",
			src:   scHeader + "func f(l *Logger) {\n\tvar p string = <>\n}\n",
			label: "l.Prefix",
		},
		{
			name:  "struct literal field",
			src:   scHeader + "// documented has one field.\ntype documented struct {\n\t// Field is documented.\n\tField int\n}\n\nfunc f() {\n\t_ = documented{<>}\n}\n",
			label: "Field",
			want:  "Field is documented.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCompletionFixture(t, tc.src)
			reader := overlay.New()
			reader.DidOpen(&protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: uri.File(f.path), Text: string(f.text)},
			})
			info, err := langfeat.ResolveCompletionDoc(f.cp, reader, langfeat.CompletionDocKey{File: f.path, Offset: f.offset, Label: tc.label})
			if err != nil {
				t.Fatalf("ResolveCompletionDoc: %v", err)
			}
			switch {
			case tc.want == "":
				if info != nil {
					t.Errorf("info = %+v, want nil", info)
				}
			case info == nil || !strings.Contains(info.Doc, tc.want):
				t.Errorf("info = %+v, want doc containing %q", info, tc.want)
			}
		})
	}
}

// TestCompletion_RankingAgainstScatteredMatches holds the rankings the gopls
// comparison showed golance had wrong.
func TestCompletion_RankingAgainstScatteredMatches(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{
			name: "nil over a scattered deep candidate",
			src:  "import \"os\"\n\nvar _ = os.Args\n\nfunc f() (int, error) {\n\treturn 0, ni<>\n}\n",
			want: "nil",
		},
		{
			name: "error local in a condition",
			src:  "import \"errors\"\n\nvar _ = errors.New\n\nfunc f() {\n\tvar err error\n\tif er<> {\n\t}\n\t_ = err\n}\n",
			want: "err",
		},
		{
			name: "prefix over a scattered match of the expected type",
			src:  "func splitNames(s string) []string { return nil }\n\nfunc f(snapshot *float64) {\n\tfor range sn<> {\n\t}\n}\n",
			want: "snapshot",
		},
		{
			name: "type over keyword",
			src:  "var x map[string]in<>\n",
			want: "int",
		},
		{
			name: "type over package",
			src:  "import \"bytes\"\n\nvar _ = bytes.Equal\n\nvar x []by<>\n",
			want: "byte",
		},
		{
			name: "member after a comma-ok define",
			src:  "type engine struct {\n\tcache map[string]int\n}\n\nfunc f(e engine) {\n\tif _, ok := e.ca<> {\n\t}\n}\n",
			want: "cache",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list := newCompletionFixture(t, "package sc\n\n"+tc.src).complete(t, langfeat.CompletionOptions{})
			if got := completionLabels(list); len(got) == 0 || got[0] != tc.want {
				t.Errorf("candidates = %v, want %q first", got[:min(len(got), 6)], tc.want)
			}
		})
	}
}

// TestCompletion_ResultCount checks that a ":=" of new names prefers the
// functions returning as many values.
func TestCompletion_ResultCount(t *testing.T) {
	src := "package sc\n\nfunc readOne() int { return 0 }\n\nfunc readThree() (int, bool, error) { return 0, false, nil }\n\nfunc f() {\n\ta, b, c := rea<>\n}\n"
	list := newCompletionFixture(t, src).complete(t, langfeat.CompletionOptions{})
	if got := completionLabels(list); len(got) == 0 || got[0] != "readThree" {
		t.Errorf("candidates = %v, want readThree first", got[:min(len(got), 6)])
	}
}
