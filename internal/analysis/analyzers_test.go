package analysis

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func itoa(n int) string { return strconv.Itoa(n) }

// analyzerCase is one analyzer run over a single-file package.
type analyzerCase struct {
	name     string
	analyzer string
	src      string
	// want is one "line: message substring" per expected diagnostic, in
	// position order. Empty means the analyzer must stay silent.
	want []string
	// fixed, when set, is the file content after applying the first fix of
	// every diagnostic.
	fixed string
}

func runAnalyzerCases(t *testing.T, cases []analyzerCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, map[string]string{"a.go": tc.src})
			pkg := f.check("")
			diags := analyze(t, newTestDriver(t, f), pkg, tc.analyzer)
			assertDiagnostics(t, diags, tc.want)
			if tc.fixed == "" {
				return
			}
			assertFixed(t, f, diags, tc.fixed)
		})
	}
}

func assertDiagnostics(t *testing.T, diags []Diagnostic, want []string) {
	t.Helper()
	got := describe(diags)
	if len(got) != len(want) {
		t.Fatalf("got %d diagnostics %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		line, msg, _ := strings.Cut(want[i], ": ")
		if !strings.HasPrefix(got[i], "a.go:"+line+": ") || !strings.Contains(got[i], msg) {
			t.Errorf("diagnostic %d = %q, want line %s containing %q", i, got[i], line, msg)
		}
	}
}

// assertFixed applies every diagnostic's first fix, compares the result with
// want and checks that it still type-checks.
func assertFixed(t *testing.T, f *fixture, diags []Diagnostic, want string) {
	t.Helper()
	var merged Fix
	for i := range diags {
		if len(diags[i].Fixes) == 0 {
			t.Fatalf("diagnostic %q has no fix", diags[i].Message)
		}
		merged.Edits = append(merged.Edits, diags[i].Fixes[0].Edits...)
	}
	file := diags[0].File
	merged.Edits = slices.Compact(merged.Edits)
	got := applyFix(t, file, merged)
	if got != want {
		t.Errorf("fixed content:\n%s\nwant:\n%s", got, want)
	}
	writeFixtureFile(t, f.root, "a.go", got)
	f.load() // the fix may have added an import
	if pkg := f.check(""); pkg.Broken {
		t.Errorf("fixed content does not type-check: %v\n%s", pkg.TypeErrors, got)
	}
}

func TestAnalyze_SimplifyRange(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "blank value",
			analyzer: "simplifyrange",
			src:      "package m\n\nfunc F(s []int) {\n\tfor i, _ := range s {\n\t\tprintln(i)\n\t}\n}\n",
			want:     []string{"4: simplify range expression"},
			fixed:    "package m\n\nfunc F(s []int) {\n\tfor i := range s {\n\t\tprintln(i)\n\t}\n}\n",
		},
		{
			name:     "blank key only",
			analyzer: "simplifyrange",
			src:      "package m\n\nfunc F(s []int) {\n\tfor _ = range s {\n\t}\n}\n",
			want:     []string{"4: simplify range expression"},
			fixed:    "package m\n\nfunc F(s []int) {\n\tfor range s {\n\t}\n}\n",
		},
		{
			name:     "blank key and value",
			analyzer: "simplifyrange",
			src:      "package m\n\nfunc F(s []int) {\n\tfor _, _ = range s {\n\t}\n}\n",
			want:     []string{"4: simplify range expression"},
			fixed:    "package m\n\nfunc F(s []int) {\n\tfor range s {\n\t}\n}\n",
		},
		{
			name:     "used value stays",
			analyzer: "simplifyrange",
			src:      "package m\n\nfunc F(s []int) {\n\tfor _, v := range s {\n\t\tprintln(v)\n\t}\n\tfor i := range s {\n\t\tprintln(i)\n\t}\n}\n",
		},
	})
}

func TestAnalyze_SimplifySlice(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "len of the sliced operand",
			analyzer: "simplifyslice",
			src:      "package m\n\nfunc F(s []int) []int {\n\treturn s[1:len(s)]\n}\n",
			want:     []string{"4: unneeded: len(s)"},
			fixed:    "package m\n\nfunc F(s []int) []int {\n\treturn s[1:]\n}\n",
		},
		{
			name:     "other operand, three-index and shadowed len stay",
			analyzer: "simplifyslice",
			src: "package m\n\nfunc F(s, t []int) {\n\t_ = s[1:len(t)]\n\t_ = s[1:len(s):len(s)]\n" +
				"\t{\n\t\tlen := func([]int) int { return 0 }\n\t\t_ = s[1:len(s)]\n\t}\n}\n",
		},
	})
}

func TestAnalyze_SimplifyCompositeLit(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "slice, pointer and map elements",
			analyzer: "simplifycompositelit",
			src: "package m\n\ntype T struct{ X int }\n\nvar (\n\ta = []T{T{1}}\n\tb = []*T{&T{2}}\n" +
				"\tc = map[T]T{T{3}: T{4}}\n)\n",
			want: []string{
				"6: redundant type in slice literal",
				"7: redundant type in slice literal",
				"8: redundant type in map literal",
				"8: redundant type in map literal",
			},
			fixed: "package m\n\ntype T struct{ X int }\n\nvar (\n\ta = []T{{1}}\n\tb = []*T{{2}}\n" +
				"\tc = map[T]T{{3}: {4}}\n)\n",
		},
		{
			name:     "interface element type and already simplified literals stay",
			analyzer: "simplifycompositelit",
			src:      "package m\n\ntype T struct{ X int }\n\nvar (\n\ta = []any{T{1}}\n\tb = []T{{1}}\n\tc = []*T{{2}}\n)\n",
		},
		{
			// As gofmt -s and gopls, only literals that spell out their
			// array or map type are simplified.
			name:     "literals of named container types stay",
			analyzer: "simplifycompositelit",
			src: "package m\n\ntype T struct{ X int }\n\ntype List []*T\n\ntype Dict map[T]T\n\nvar (\n" +
				"\ta = List{&T{1}}\n\tb = Dict{T{3}: T{4}}\n\tc = []List{{&T{5}}}\n)\n",
		},
	})
}

func TestAnalyze_UnusedParams(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "unused parameter of a called function and method",
			analyzer: "unusedparams",
			src: "package m\n\ntype T struct{}\n\nfunc f(x, y int) int { return x }\n\n" +
				"func (T) m(s string) int { return 1 + 1 }\n\nfunc F() { f(1, 2); T{}.m(\"\") }\n",
			want: []string{"5: unused parameter: y", "7: unused parameter: s"},
			fixed: "package m\n\ntype T struct{}\n\nfunc f(x, _ int) int { return x }\n\n" +
				"func (T) m(_ string) int { return 1 + 1 }\n\nfunc F() { f(1, 2); T{}.m(\"\") }\n",
		},
		{
			name:     "exported, value use, interface method and stub stay",
			analyzer: "unusedparams",
			src: "package m\n\ntype i interface{ m(int) }\n\ntype T struct{}\n\nfunc (T) m(x int) { println() }\n\n" +
				"func F(x int) {}\n\nfunc g(x int) int { return 1 }\n\nvar V = g\n\n" +
				"func h(x int) { panic(\"todo\") }\n\nfunc G() { h(1); var _ i = T{} }\n",
		},
	})
}

func TestAnalyze_UnusedFunc(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "unreferenced function and method",
			analyzer: "unusedfunc",
			src: "package m\n\ntype T struct{}\n\n// f is dead.\nfunc f() { f() }\n\n" +
				"func (T) m() {}\n\nvar _ T\n",
			want:  []string{`6: function "f" is unused`, `8: method "m" is unused`},
			fixed: "package m\n\ntype T struct{}\n\nvar _ T\n",
		},
		{
			name:     "exported, referenced, interface, linkname and init stay",
			analyzer: "unusedfunc",
			src: "package m\n\nimport _ \"unsafe\"\n\ntype i interface{ m() }\n\ntype T struct{}\n\n" +
				"func (T) m() {}\n\nfunc F() { g(); var _ i = T{} }\n\nfunc g() {}\n\nfunc init() {}\n\n" +
				"//go:linkname h runtime.h\nfunc h() {}\n\n//export k\nfunc k() {}\n",
		},
	})
}

func TestAnalyze_UnusedDeclarations(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "variables, constants and types",
			analyzer: "unusedfunc",
			src: "package m\n\nvar v = 1\n\nconst c = 2\n\n// t is dead.\ntype t struct{}\n\n" +
				"func (t) String() string { return \"\" }\n\nvar (\n\tw int\n\tK int\n)\n",
			want: []string{
				`3: var "v" is unused`, `5: const "c" is unused`, `13: var "w" is unused`,
			},
		},
		{
			name:     "a type methods are declared on stays, as for gopls",
			analyzer: "unusedfunc",
			src: "package m\n\ntype own struct{}\n\nfunc (x *own) G() *own { return x.G() }\n\n" +
				"type blank struct{}\n\nfunc (blank) _() {}\n\ntype T struct{}\n\ntype a = T\n\nfunc (a) String() string { return \"\" }\n",
		},
		{
			name:     "an embedded interface is not a declared method",
			analyzer: "unusedfunc",
			src:      "package m\n\ntype s struct{ error }\n\ntype i interface{ error }\n",
			want:     []string{`3: type "s" is unused`, `5: type "i" is unused`},
		},
		{
			name:     "referenced, exported, numbered and linked stay",
			analyzer: "unusedfunc",
			src: "package m\n\nimport _ \"unsafe\"\n\nconst (\n\ta = iota\n\tb\n)\n\nvar V = x\n\nvar x = a\n\n" +
				"type T t\n\ntype t int\n\nvar _ = 1\n\n//go:linkname l runtime.l\nvar l int\n",
		},
		{
			name:     "a dead variable with a side effect keeps its initializer",
			analyzer: "unusedfunc",
			src:      "package m\n\nfunc F() int { return 1 }\n\nvar v = F()\n",
			want:     []string{`5: var "v" is unused`},
		},
	})
}

func TestAnalyze_InferTypeArgs(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "all arguments inferable",
			analyzer: "infertypeargs",
			src:      "package m\n\nfunc f[T, U any](T, U) {}\n\nfunc F() {\n\tf[int, string](1, \"\")\n}\n",
			want:     []string{"6: unnecessary type arguments"},
			fixed:    "package m\n\nfunc f[T, U any](T, U) {}\n\nfunc F() {\n\tf(1, \"\")\n}\n",
		},
		{
			name:     "argument not inferable",
			analyzer: "infertypeargs",
			src:      "package m\n\nfunc f[T, U any](T) {}\n\nfunc F() {\n\tf[int, string](1)\n}\n",
		},
		{
			name:     "only the tail can go",
			analyzer: "infertypeargs",
			src:      "package m\n\nfunc f[T, U any](U) (t T) { return }\n\nfunc F() {\n\t_ = f[int, string](\"\")\n}\n",
			want:     []string{"6: unnecessary type arguments"},
			fixed:    "package m\n\nfunc f[T, U any](U) (t T) { return }\n\nfunc F() {\n\t_ = f[int](\"\")\n}\n",
		},
		{
			name:     "untyped constant would change the type",
			analyzer: "infertypeargs",
			src:      "package m\n\nfunc f[T any](T) {}\n\nfunc F() {\n\tf[int64](1)\n}\n",
		},
	})
}

func TestAnalyze_Deprecated(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "deprecated standard library function and package",
			analyzer: "deprecated",
			src: "package m\n\nimport (\n\t\"io/ioutil\"\n\t\"strings\"\n)\n\nfunc F() {\n\t_, _ = ioutil.ReadFile(\"x\")\n" +
				"\t_ = strings.Title(\"x\")\n}\n",
			want: []string{
				`4: "io/ioutil" is deprecated: `,
				"9: ioutil.ReadFile is deprecated: ",
				"10: strings.Title is deprecated: ",
			},
		},
		{
			name:     "current API and own deprecated symbol stay",
			analyzer: "deprecated",
			src:      "package m\n\nimport \"strings\"\n\n// Old is old.\n//\n// Deprecated: no.\nfunc Old() {}\n\nfunc F() { Old(); _ = strings.ToUpper(\"x\") }\n",
		},
	})
}

func TestAnalyze_EmbedDirective(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "missing embed import",
			analyzer: "embed",
			src:      "package m\n\n//go:embed a.go\nvar s string\n",
			want:     []string{`3: must import "embed" when using go:embed directives`},
			fixed:    "package m\n\nimport _ \"embed\"\n\n//go:embed a.go\nvar s string\n",
		},
		{
			name:     "initialized, multiple and local variables",
			analyzer: "embed",
			src: "package m\n\nimport _ \"embed\"\n\n//go:embed a.go\nvar s string = \"\"\n\n//go:embed a.go\nvar a, b string\n\n" +
				"func F() {\n\t//go:embed a.go\n\tvar l string\n\t_ = l\n}\n",
			want: []string{
				"5: go:embed directive cannot apply to var with initializer",
				"8: go:embed directive must apply to a single var",
				"12: go:embed directive cannot apply to local var",
			},
		},
		{
			name:     "well formed",
			analyzer: "embed",
			src:      "package m\n\nimport _ \"embed\"\n\n//go:embed a.go\nvar s string\n\nvar (\n\t//go:embed a.go\n\tb []byte\n)\n",
		},
	})
}

func TestAnalyze_TypeErrorAnalyzers(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "no new variables",
			analyzer: "nonewvars",
			src:      "package m\n\nfunc F() {\n\tx := 1\n\tx := 2\n\t_ = x\n}\n",
			want:     []string{"5: no new variables on left side of :="},
			fixed:    "package m\n\nfunc F() {\n\tx := 1\n\tx = 2\n\t_ = x\n}\n",
		},
		{
			name:     "results returned from a function without results",
			analyzer: "noresultvalues",
			src:      "package m\n\nfunc F() {\n\treturn 1, 2\n}\n",
			want:     []string{"4: too many return values"},
			fixed:    "package m\n\nfunc F() {\n\treturn\n}\n",
		},
		{
			name:     "a returned call is not deleted",
			analyzer: "noresultvalues",
			src:      "package m\n\nfunc g() int { return 1 }\n\nfunc F() {\n\treturn g()\n}\n",
		},
		{
			name:     "a returned receive is not deleted",
			analyzer: "noresultvalues",
			src:      "package m\n\nfunc F(c chan int) {\n\treturn <-c\n}\n",
		},
		{
			name:     "wrong result count with results stays",
			analyzer: "noresultvalues",
			src:      "package m\n\nfunc F() int {\n\treturn 1, 2\n}\n",
		},
		{
			name:     "other type errors stay",
			analyzer: "nonewvars",
			src:      "package m\n\nfunc F() {\n\tx = 1\n}\n",
		},
	})
}

// The titles are gopls's, so that the same fix is not listed under two names.
func TestAnalyze_TypeErrorFixTitles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ analyzer, src, title string }{
		{"nonewvars", "package m\n\nfunc F() {\n\tx := 1\n\tx := 2\n\t_ = x\n}\n", "Change ':=' to '='"},
		{"noresultvalues", "package m\n\nfunc F() {\n\treturn 1\n}\n", "Delete return values"},
	} {
		t.Run(tc.analyzer, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, map[string]string{"a.go": tc.src})
			diags := analyze(t, newTestDriver(t, f), f.check(""), tc.analyzer)
			if len(diags) != 1 || len(diags[0].Fixes) != 1 || diags[0].Fixes[0].Title != tc.title {
				t.Errorf("got %+v, want one fix titled %q", diags, tc.title)
			}
		})
	}
}

func TestAnalyze_MapRange(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "range over maps.Keys and maps.Values",
			analyzer: "maprange",
			src: "package m\n\nimport \"maps\"\n\nfunc F(m map[int]int) {\n\tfor k := range maps.Keys(m) {\n\t\tprintln(k)\n\t}\n" +
				"\tfor v := range maps.Values(m) {\n\t\tprintln(v)\n\t}\n}\n",
			want: []string{"6: unnecessary and inefficient call of maps.Keys", "9: unnecessary and inefficient call of maps.Values"},
		},
		{
			name:     "plain range stays",
			analyzer: "maprange",
			src:      "package m\n\nfunc F(m map[int]int) {\n\tfor k := range m {\n\t\tprintln(k)\n\t}\n}\n",
		},
	})
}

// TestAnalyze_Upstream proves one finding and one clean run for analyzers
// taken from golang.org/x/tools, covering the driver services each needs.
func TestAnalyze_Upstream(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "printf finds a format mismatch",
			analyzer: "printf",
			src:      "package m\n\nimport \"fmt\"\n\nfunc F() {\n\tfmt.Printf(\"%d\", \"x\")\n}\n",
			want:     []string{"6: fmt.Printf format %d has arg"},
		},
		{
			name:     "lostcancel",
			analyzer: "lostcancel",
			src:      "package m\n\nimport \"context\"\n\nfunc F() {\n\tctx, _ := context.WithCancel(context.Background())\n\t_ = ctx\n}\n",
			want:     []string{"6: the cancel function returned by context.WithCancel should be called"},
		},
		{
			name:     "lostcancel knows log.Fatal does not return through facts",
			analyzer: "lostcancel",
			src: "package m\n\nimport (\n\t\"context\"\n\t\"log\"\n)\n\nfunc F(b bool) {\n\tctx, cancel := context.WithCancel(context.Background())\n" +
				"\tif b {\n\t\tlog.Fatal(ctx)\n\t}\n\tcancel()\n}\n",
		},
		{
			name:     "nilness uses SSA",
			analyzer: "nilness",
			src:      "package m\n\nfunc F(p *int) {\n\tif p == nil {\n\t\tprintln(*p)\n\t}\n}\n",
			want:     []string{"5: nil dereference in load"},
		},
		{
			name:     "modernize minmax",
			analyzer: "minmax",
			src:      "package m\n\nfunc F(a, b int) int {\n\tx := a\n\tif a < b {\n\t\tx = b\n\t}\n\treturn x\n}\n",
			want:     []string{"5: if statement can be modernized using max"},
			fixed:    "package m\n\nfunc F(a, b int) int {\n\tx := max(a, b)\n\treturn x\n}\n",
		},
		{
			name:     "stdversion sees the module version",
			analyzer: "stdversion",
			src:      "//go:build go1.21\n\npackage m\n\nimport \"slices\"\n\nfunc F(s []int) {\n\tfor range slices.Values(s) {\n\t}\n}\n",
			want:     []string{"8: slices.Values requires go1.23 or later"},
		},
		{
			name:     "analyzers needing correct types are skipped on a broken package",
			analyzer: "printf",
			src:      "package m\n\nimport \"fmt\"\n\nfunc F() {\n\tfmt.Printf(\"%d\", \"x\")\n\tundefined()\n}\n",
		},
	})
}

// gopls runs stringintconv among its fixers, so it is a hint, not a warning.
func TestAnalyzers_StringIntConvSeverity(t *testing.T) {
	t.Parallel()
	if got := lookupAnalyzers(t, "stringintconv")[0].Severity; got != SeverityHint {
		t.Errorf("stringintconv severity = %d, want %d", got, SeverityHint)
	}
}

func TestAnalyze_DiagnosticMetadata(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"a.go": "package m\n\nimport \"io/ioutil\"\n\nfunc F(a, b int) int {\n\t_, _ = ioutil.ReadFile(\"x\")\n\tfor i, _ := range []int{} {\n\t\tprintln(i)\n\t}\n\tx := a\n\tif a < b {\n\t\tx = b\n\t}\n\treturn x\n}\n",
	})
	diags := analyze(t, newTestDriver(t, f), f.check(""), "deprecated", "simplifyrange", "minmax")

	type meta struct {
		analyzer string
		severity Severity
		code     string
		url      string
		tags     []Tag
	}
	want := []meta{
		{"deprecated", SeverityHint, "default", "https://pkg.go.dev/golang.org/x/tools/gopls/internal/analysis/deprecated", []Tag{TagDeprecated}},
		{"deprecated", SeverityHint, "default", "https://pkg.go.dev/golang.org/x/tools/gopls/internal/analysis/deprecated", []Tag{TagDeprecated}},
		{"simplifyrange", SeverityInformation, "default", "https://pkg.go.dev/golang.org/x/tools/gopls/internal/analysis/simplifyrange", []Tag{TagUnnecessary}},
		{"minmax", SeverityHint, "default", "https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/modernize#hdr-Analyzer_minmax", nil},
	}
	if len(diags) != len(want) {
		t.Fatalf("got %d diagnostics %q, want %d", len(diags), describe(diags), len(want))
	}
	for i, w := range want {
		d := diags[i]
		if d.Analyzer != w.analyzer || d.Severity != w.severity || d.Code != w.code || d.CodeURL != w.url || !slices.Equal(d.Tags, w.tags) {
			t.Errorf("diagnostic %d = {%s %d %s %s %v}, want %+v", i, d.Analyzer, d.Severity, d.Code, d.CodeURL, d.Tags, w)
		}
	}
}

func TestEnabled_Settings(t *testing.T) {
	t.Parallel()
	names := func(as []*Analyzer) []string {
		out := make([]string, len(as))
		for i, a := range as {
			out[i] = a.Name()
		}
		return out
	}
	defaults := names(Enabled(nil))
	for _, off := range []string{"shadow", "fieldalignment", "appendclipped", "slicesdelete"} {
		if slices.Contains(defaults, off) {
			t.Errorf("%s is enabled by default", off)
		}
		if !slices.Contains(names(Enabled(map[string]bool{off: true})), off) {
			t.Errorf("%s cannot be enabled", off)
		}
	}
	if slices.Contains(names(Enabled(map[string]bool{"printf": false})), "printf") {
		t.Error("printf cannot be disabled")
	}
	for name, on := range DefaultSettings() {
		if on != slices.Contains(defaults, name) {
			t.Errorf("DefaultSettings()[%q] = %v disagrees with Enabled(nil)", name, on)
		}
	}
}
