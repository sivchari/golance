package langfeat_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// deepSource declares what a deep candidate is reached through.
const deepSource = scHeader + `type flagSet struct{ usage string }

func (flagSet) FlagUsages() string { return "" }

type command struct{}

func (command) Flags() flagSet { return flagSet{} }

`

func TestCompletion_DeepSearch(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name: "method of a method's result",
			src:  deepSource + "func f(cmd command) {\n\tvar s string\n\ts = FlagU<>\n\t_ = s\n}\n",
			want: []string{"cmd.Flags().FlagUsages"},
		},
		{
			name: "field of a method's result",
			src:  deepSource + "func f(cmd command) {\n\tvar s string\n\ts = usag<>\n\t_ = s\n}\n",
			want: []string{"cmd.Flags().usage"},
		},
		{
			name: "member of a local",
			src:  deepSource + "func f(set flagSet) {\n\ttakesString(usag<>)\n}\n\nfunc takesString(string) {}\n",
			want: []string{"set.usage"},
		},
		{
			name: "function of an imported package",
			src:  scHeader + "func f() {\n\tvar c *dep.Config\n\tc = NewCon<>\n\t_ = c\n}\n",
			want: []string{"dep.NewConfig"},
		},
		{
			name:   "no member is reached through a call taking arguments",
			src:    deepSource + "func pick(int) command { return command{} }\n\nfunc f() {\n\tvar s string\n\ts = FlagU<>\n\t_ = s\n}\n",
			absent: []string{"pick().Flags().FlagUsages"},
		},
		{
			name:   "no more than two selectors are added",
			src:    scHeader + "type zzC struct{ Name string }\ntype zzB struct{ C zzC }\ntype zzA struct{ B zzB }\n\nfunc f(zz zzA) {\n\tvar s string\n\ts = zz<>\n\t_ = s\n}\n",
			absent: []string{"zz.B.C.Name"},
		},
		{
			name:   "scattered letters reach nothing",
			src:    deepSource + "func f(cmd command) {\n\tvar s string\n\ts = cusa<>\n\t_ = s\n}\n",
			absent: []string{"cmd.Flags().usage"},
		},
		{
			name:   "nothing is reached where anything will do",
			src:    deepSource + "func takesAny(any) {}\n\nfunc f(set flagSet) {\n\ttakesAny(usag<>)\n}\n",
			absent: []string{"set.usage"},
		},
		{
			name:   "no method taking arguments is reached",
			src:    deepSource + "func (flagSet) Join(string) string { return \"\" }\n\nfunc f(set flagSet) {\n\tvar s string\n\ts = Joi<>\n\t_ = s\n}\n",
			absent: []string{"set.Join"},
		},
	})
}

func TestCompletion_ScopeRank(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:  "inner scope before outer",
			src:   scHeader + "func f() {\n\tzzAlpha := 1\n\t{\n\t\tzzBeta := 2\n\t\t_ = zz<>\n\t\t_ = zzBeta\n\t}\n\t_ = zzAlpha\n}\n",
			first: []string{"zzBeta", "zzAlpha"},
		},
		{
			name:  "local before package level",
			src:   scHeader + "var zzAlpha int\n\nfunc f() {\n\tzzBeta := 2\n\t_ = zz<>\n\t_ = zzBeta\n}\n",
			first: []string{"zzBeta", "zzAlpha"},
		},
	})
}

func TestCompletion_ExpectedBasic(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name: "conversion to the expected type",
			src:  scHeader + "func use(int) {}\n\nfunc f() {\n\tuse(<>)\n}\n",
			want: []string{"int()"},
		},
		{
			name:  "a call returning nothing ranks below one returning something",
			src:   scHeader + "func use(int) {}\n\nfunc zzNothing() {}\n\nfunc zzOther() string { return \"\" }\n\nfunc f() {\n\tuse(zz<>)\n}\n",
			first: []string{"zzOther", "zzNothing"},
		},
		{
			name:  "nothing is expected of a tagless case",
			src:   scHeader + "func f(ready bool, anum int) {\n\tswitch {\n\tcase <>\n\t}\n}\n",
			first: []string{"anum", "ready"},
		},
	})
}

func TestCompletion_FormatVerb(t *testing.T) {
	const decls = scHeader + "type level int\n\nfunc (level) String() string { return \"\" }\n\nfunc logf(format string, args ...any) {}\n\nconst byName = \"%s\"\n\n"
	runCompletionCases(t, []completionCase{
		{
			name:  "a string verb asks for a Stringer",
			src:   decls + "func f(zzCount int, zzLevel level) {\n\tlogf(\"%s\", zz<>)\n}\n",
			first: []string{"zzLevel"},
		},
		{
			name:  "a number verb",
			src:   decls + "func f(zzName string, zzTotal int) {\n\tlogf(\"%[1]d\", zz<>)\n}\n",
			first: []string{"zzTotal"},
		},
		{
			name:  "the verb of the second operand, in a named format",
			src:   decls + "func f(zzCount int, zzName string) {\n\tlogf(byName+\"\", zzCount)\n\tlogf(byName, zz<>)\n}\n",
			first: []string{"zzName"},
		},
	})
}

// TestCompletion_NameBeforeDot checks that the name before a dot or a bracket
// is wanted for what the whole expression is wanted for.
func TestCompletion_NameBeforeDot(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:  "returned call",
			src:   scHeader + "func f() error {\n\tvar zzAlpha int\n\tvar zzErr error\n\t_ = zzAlpha\n\treturn zz<>x.Error()\n}\n",
			first: []string{"zzErr"},
		},
		{
			name:  "indexed argument",
			src:   scHeader + "func use(string) {}\n\nfunc f(zzAlpha []int, zzName string) {\n\tuse(zz<>[0])\n}\n",
			first: []string{"zzName"},
		},
	})
}

func TestCompletion_Assignees(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:  "a call returning two values fills a variadic call",
			src:   scHeader + "func expect(actual any, extra ...any) {}\n\nfunc zzPair() (int, error) { return 0, nil }\n\nfunc f(zzAny int) {\n\texpect(zz<>)\n}\n",
			first: []string{"zzPair"},
		},
		{
			name:  "a new name expects nothing, whatever an outer one holds",
			src:   scHeader + "func f(zzName string, zzCount int) {\n\tvar out string\n\t_ = out\n\tif true {\n\t\tout := zz<>\n\t\t_ = out\n\t}\n}\n",
			first: []string{"zzCount"},
		},
		{
			name:  "a new name holds what the call now there returns",
			src:   scHeader + "func zzCert(b int) (*int, error) { return nil, nil }\n\nfunc zzSigner(b int) (string, error) { return \"\", nil }\n\nfunc f(key int) {\n\t_, err := zz<>Signer(key)\n\t_ = err\n}\n",
			first: []string{"zzSigner"},
		},
		{
			name:  "a return of one value ranks no call down for its results",
			src:   scHeader + "var zzB int\n\nfunc zzA() (int, int) { return 0, 0 }\n\nfunc f() error {\n\treturn zz<>\n}\n",
			first: []string{"zzA", "zzB"},
		},
		{
			name:   "postfix statements only where a statement may stand",
			src:    scHeader + "func f(zzCount int) {\n\t_ = zzCount.pri<>\n}\n",
			absent: []string{"print!"},
			opts:   snippetOpts,
		},
		{
			name:  "the assigned slice is what append is given",
			src:   scHeader + "func f(zzAlpha int, zzNotes []string) {\n\tzzNotes = append(zz<>)\n}\n",
			first: []string{"zzNotes"},
		},
	})
}

func TestCompletion_TypeArgument(t *testing.T) {
	const decls = scHeader + "type zzBox[T any] struct{}\n\ntype zzKind int\n\nfunc zzMake[T any]() {}\n\n"
	runCompletionCases(t, []completionCase{
		{
			name:   "of a generic type",
			src:    decls + "func f(zzValue zzBox[zz<>]) {}\n",
			want:   []string{"zzKind"},
			absent: []string{"zzMake", "zzValue"},
		},
		{
			name:   "of a generic function",
			src:    decls + "func f() {\n\tzzMake[zz<>]()\n}\n",
			want:   []string{"zzKind"},
			absent: []string{"zzMake"},
		},
	})
}

func TestCompletion_QualifiedType(t *testing.T) {
	const decls = scHeader + "var zzValue int\n\ntype zzKind int\n\n"
	runCompletionCases(t, []completionCase{
		{
			name:   "the name before the dot",
			src:    decls + "func f(a zz<>pkg.Name) {}\n",
			want:   []string{"zzKind"},
			absent: []string{"zzValue"},
		},
		{
			name:   "the name after the dot",
			src:    scHeader + "func f(a dep.<>Color) {}\n",
			want:   []string{"Color", "Config"},
			absent: []string{"NewConfig", "Red"},
		},
		{
			name:   "the type of a composite literal",
			src:    decls + "func f() {\n\t_ = &zz<>pkg.Name{}\n}\n",
			want:   []string{"zzKind"},
			absent: []string{"zzValue"},
		},
	})
}

func TestCompletion_PointerType(t *testing.T) {
	const decls = scHeader + "type zzNamer interface{ Name() string }\n\ntype zzOther interface{ Name() string }\n\ntype zzImpl struct{}\n\nfunc (*zzImpl) Name() string { return \"\" }\n\n"
	runCompletionCases(t, []completionCase{
		{
			name:   "asserted after a star",
			src:    decls + "func f(x zzNamer) {\n\t_ = x.(*zz<>)\n}\n",
			want:   []string{"zzImpl"},
			absent: []string{"zzOther", "zzNamer"},
		},
		{
			name:   "listed after a star by a type switch",
			src:    decls + "func f(x zzNamer) {\n\tswitch x.(type) {\n\tcase *zz<>:\n\t}\n}\n",
			want:   []string{"zzImpl"},
			absent: []string{"zzOther", "zzNamer"},
		},
	})
}

func TestCompletion_Ranged(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:  "two variables take no integer",
			src:   scHeader + "func f(zzCount int, zzItems []bool) {\n\tfor _, v := range zz<> {\n\t\t_ = v\n\t}\n}\n",
			first: []string{"zzItems"},
		},
		{
			name:  "one variable takes an integer",
			src:   scHeader + "func f(zzAlpha bool, zzCount int) {\n\tfor i := range zz<> {\n\t\t_ = i\n\t}\n}\n",
			first: []string{"zzCount"},
		},
	})
}

func TestCompletion_TestFileSymbols(t *testing.T) {
	const src = scHeader + "func f() {\n\tonlyT<>\n}\n"
	for _, tt := range []struct {
		file string
		want bool
	}{
		{file: "zz_scratch.go", want: false},
		{file: "zz_scratch_test.go", want: true},
	} {
		t.Run(tt.file, func(t *testing.T) {
			labels := completionLabels(newCompletionFixtureIn(t, tt.file, src).complete(t, langfeat.CompletionOptions{}))
			if got := slices.Contains(labels, "onlyTests"); got != tt.want {
				t.Errorf("onlyTests offered = %v, want %v, in %q", got, tt.want, labels)
			}
		})
	}
}

// TestCompletion_NewerThanTheFile checks that what the file's Go version
// does not have yet is not offered.
func TestCompletion_NewerThanTheFile(t *testing.T) {
	const imports = "package sc\n\nimport (\n\t\"errors\"\n\t\"strings\"\n\t\"time\"\n)\n\nvar (\n\t_ time.Time\n\t_ = errors.New\n)\n\n"
	for _, tt := range []struct {
		name, body, label string
	}{
		{name: "a function", body: "func f() {\n\tstrings.Cut<>\n}\n", label: "CutPrefix"},
		{name: "a method", body: "func f(t time.Time) {\n\tt.Comp<>\n}\n", label: "Compare"},
		{name: "a deep candidate", body: "func f() {\n\tvar e error = Joi<>\n\t_ = e\n}\n", label: "errors.Join"},
	} {
		for _, old := range []bool{true, false} {
			src := imports + tt.body
			if old {
				src = "//go:build go1.19\n\n" + src
			}
			t.Run(fmt.Sprintf("%s, old file %v", tt.name, old), func(t *testing.T) {
				labels := completionLabels(newCompletionFixture(t, src).complete(t, langfeat.CompletionOptions{}))
				if got := slices.Contains(labels, tt.label); got == old {
					t.Errorf("%s offered = %v, want %v, in %q", tt.label, got, !old, labels)
				}
			})
		}
	}
}

func TestCompletion_DeepTies(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:   "deep candidates scoring alike are kept as found",
			src:    scHeader + "type zzDeep struct{ Dd, Cc, Bb, Aa int }\n\nfunc f(zzv zzDeep) {\n\tvar n int = zzv<>\n\t_ = n\n}\n",
			want:   []string{"zzv.Bb", "zzv.Cc", "zzv.Dd"},
			absent: []string{"zzv.Aa"},
		},
		{
			name:   "nothing is appended on the left of an append over several lines",
			src:    scHeader + "var zzTypes []int\n\nfunc init() {\n\tzz<>Types = append(zzTypes,\n\t\t1,\n\t)\n}\n",
			want:   []string{"zzTypes"},
			absent: []string{"zzTypes = append(zzTypes, )"},
		},
		{
			name:  "nothing is expected under a not",
			src:   scHeader + "func f(zzBool bool, zzCount int) {\n\t_ = zzCount == 0 || !zz<>\n}\n",
			first: []string{"zzBool"},
		},
		{
			name:   "the type of a literal written over several lines in a call",
			src:    scHeader + "func g(any) {}\n\nfunc f() {\n\tg(&dep.<>Config{\n\t\tName: \"\",\n\t})\n}\n",
			want:   []string{"Config"},
			absent: []string{"NewConfig"},
		},
		{
			name: "a make is found by its type",
			src:  scHeader + "func f() {\n\tvar m map[string]int = in<>\n\t_ = m\n}\n",
			want: []string{"make(map[string]int)"},
		},
	})
}

// TestCompletion_Derived checks how a value is written when only something
// derived from it has the expected type.
func TestCompletion_Derived(t *testing.T) {
	tests := []struct {
		name, src, label string
		want             string // the text the line reads once accepted
	}{
		{
			name:  "slice of an array",
			src:   scHeader + "func f(zzArray [3]int) {\n\tvar s []int\n\ts = zzArr<>\n\t_ = s\n}\n",
			label: "zzArray",
			want:  "s = zzArray[:]",
		},
		{
			name:  "what a pointer points to",
			src:   scHeader + "func f(zzPointer *int) {\n\tvar n int\n\tn = zzPoi<>\n\t_ = n\n}\n",
			label: "zzPointer",
			want:  "n = *zzPointer",
		},
		{
			name:  "address of a variable",
			src:   scHeader + "func f(zzValue int) {\n\tvar p *int\n\tp = zzVal<>\n\t_ = p\n}\n",
			label: "zzValue",
			want:  "p = &zzValue",
		},
		{
			name:  "element of a slice",
			src:   scHeader + "func f(zzWords []string) {\n\tvar s string\n\ts = zzWo<>\n\t_ = s\n}\n",
			label: "zzWords",
			want:  "s = zzWords[${1:}]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCompletionFixture(t, tt.src)
			list := f.complete(t, langfeat.CompletionOptions{Snippets: true})
			item, ok := findItem(list, tt.label)
			if !ok {
				t.Fatalf("missing %q in %q", tt.label, completionLabels(list))
			}
			if got := f.accept(list, &item); !strings.Contains(got, "\t"+tt.want+"\n") {
				t.Errorf("accepting %q gives\n%s\nwant a line %q", tt.label, got, tt.want)
			}
		})
	}
}

// TestCompletion_ExpectedPackage checks that the package declaring the
// expected type is offered though the file does not import it.
func TestCompletion_ExpectedPackage(t *testing.T) {
	src := "package sc\n\nfunc f() {\n\ttakesContext(cont<>)\n}\n"
	list := newCompletionFixture(t, src).complete(t, langfeat.CompletionOptions{})
	item, ok := findItem(list, "context")
	if !ok {
		t.Fatalf("missing \"context\" in %q", completionLabels(list))
	}
	if len(item.AdditionalTextEdits) == 0 {
		t.Errorf("context = %+v, want the import added with it", item)
	}
}

func TestMergeUnimported_ByScore(t *testing.T) {
	items := []langfeat.CompletionItem{{Label: "high", Score: 2}, {Label: "low", Score: 0.1}, {Label: "errors", Score: 0.5}}
	candidates := []langfeat.CompletionItem{{Label: "middle", Score: 0.9}, {Label: "errors", Score: 0.9}}
	got := completionLabels(&langfeat.CompletionList{Items: langfeat.MergeUnimported(items, candidates)})
	if want := []string{"high", "middle", "errors", "low"}; !slices.Equal(got, want) {
		t.Errorf("MergeUnimported = %q, want %q", got, want)
	}
}
