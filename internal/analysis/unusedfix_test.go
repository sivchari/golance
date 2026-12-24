package analysis

import (
	"go/format"
	"strings"
	"testing"
)

// deletionCase is one unused declaration and what its quick fix leaves.
type deletionCase struct {
	name string
	src  string
	// flagged is part of the message of the diagnostic whose fix is applied.
	flagged string
	// fixed is the file afterwards; "" means no fix is offered.
	fixed string
}

func TestAnalyze_UnusedDeclarationFixes(t *testing.T) {
	t.Parallel()
	cases := []deletionCase{
		{
			name:    "the only user of an import takes it along",
			src:     "package m\n\nimport \"strings\"\n\nfunc f() string { return strings.ToUpper(\"x\") }\n",
			flagged: `"f"`,
			fixed:   "package m\n",
		},
		{
			name: "one import of a group",
			src: "package m\n\nimport (\n\t\"strings\"\n\t\"time\"\n)\n\n" +
				"var d = time.Second\n\nvar V = strings.ToUpper\n",
			flagged: `"d"`,
			fixed:   "package m\n\nimport (\n\t\"strings\"\n)\n\nvar V = strings.ToUpper\n",
		},
		{
			name:    "an import used elsewhere stays",
			src:     "package m\n\nimport \"time\"\n\nvar d = time.Second\n\nvar V = time.Minute\n",
			flagged: `"d"`,
			fixed:   "package m\n\nimport \"time\"\n\nvar V = time.Minute\n",
		},
		{
			name:    "a dot import",
			src:     "package m\n\nimport . \"math\"\n\nvar v = Pi\n\nvar V int\n",
			flagged: `"v"`,
			fixed:   "package m\n\nvar V int\n",
		},
		{
			name: "the blank line between groups of imports stays",
			src: "package m\n\nimport (\n\t\"strings\"\n\t\"time\"\n\n\t\"math\"\n)\n\n" +
				"var d = time.Second\n\nvar V = strings.ToUpper\n\nvar W = math.Pi\n",
			flagged: `"d"`,
			fixed:   "package m\n\nimport (\n\t\"strings\"\n\n\t\"math\"\n)\n\nvar V = strings.ToUpper\n\nvar W = math.Pi\n",
		},
		{
			name: "a whole group of imports goes with its separator",
			src: "package m\n\nimport (\n\t\"strings\"\n\t\"time\"\n\n\t\"math\"\n)\n\n" +
				"func f() { _, _ = time.Second, strings.ToUpper }\n\nvar W = math.Pi\n",
			flagged: `"f"`,
			fixed:   "package m\n\nimport (\n\t\"math\"\n)\n\nvar W = math.Pi\n",
		},
		{
			name: "a middle group of imports leaves one blank line",
			src: "package m\n\nimport (\n\t\"math\"\n\n\t\"strings\"\n\t\"time\"\n\n\t\"unicode\"\n)\n\n" +
				"func f() { _, _ = time.Second, strings.ToUpper }\n\nvar W, X = math.Pi, unicode.MaxRune\n",
			flagged: `"f"`,
			fixed:   "package m\n\nimport (\n\t\"math\"\n\n\t\"unicode\"\n)\n\nvar W, X = math.Pi, unicode.MaxRune\n",
		},
		{
			name: "the end of one group of imports and the start of the next",
			src: "package m\n\nimport (\n\t\"math\"\n\t\"time\"\n\n\t\"strings\"\n\t\"unicode\"\n)\n\n" +
				"func f() { _, _ = time.Second, strings.ToUpper }\n\nvar W, X = math.Pi, unicode.MaxRune\n",
			flagged: `"f"`,
			fixed:   "package m\n\nimport (\n\t\"math\"\n\n\t\"unicode\"\n)\n\nvar W, X = math.Pi, unicode.MaxRune\n",
		},
		{
			name:    "the doc comment and the trailing one",
			src:     "package m\n\nvar (\n\t// v is dead.\n\tv = 1 // really\n\tW = 2\n)\n",
			flagged: `"v"`,
			fixed:   "package m\n\nvar (\n\tW = 2\n)\n",
		},
		{
			name:    "the last of a group",
			src:     "package m\n\nvar (\n\tW = 2\n\n\tv = 1\n)\n",
			flagged: `"v"`,
			fixed:   "package m\n\nvar (\n\tW = 2\n)\n",
		},
		{
			name:    "one name of several with its value",
			src:     "package m\n\nimport \"time\"\n\nvar d, W = time.Second, 2\n",
			flagged: `"d"`,
			fixed:   "package m\n\nvar W = 2\n",
		},
		{
			name:    "the last name of several",
			src:     "package m\n\nvar W, v = 1, 2\n",
			flagged: `"v"`,
			fixed:   "package m\n\nvar W = 1\n",
		},
		{
			name:    "one name of several without values",
			src:     "package m\n\nvar v, W int\n",
			flagged: `"v"`,
			fixed:   "package m\n\nvar W int\n",
		},
		{
			name:    "a value with effects is still evaluated",
			src:     "package m\n\nfunc F() int { return 1 }\n\nvar v = F()\n",
			flagged: `"v"`,
			fixed:   "package m\n\nfunc F() int { return 1 }\n\nvar _ = F()\n",
		},
		{
			name:    "one of the results of a call",
			src:     "package m\n\nfunc F() (int, int) { return 1, 2 }\n\nvar v, W = F()\n",
			flagged: `"v"`,
			fixed:   "package m\n\nfunc F() (int, int) { return 1, 2 }\n\nvar _, W = F()\n",
		},
		{
			name:    "a constant whose expression the next one repeats",
			src:     "package m\n\nconst (\n\tx = 1\n\tY\n)\n",
			flagged: `"x"`,
			fixed:   "package m\n\nconst (\n\t_ = 1\n\tY\n)\n",
		},
		{
			name:    "a constant repeating an expression",
			src:     "package m\n\nconst (\n\tX = 1\n\ty\n\tZ\n)\n",
			flagged: `"y"`,
			fixed:   "package m\n\nconst (\n\tX = 1\n\tZ\n)\n",
		},
		{
			name:    "constants numbered and all unused",
			src:     "package m\n\n// Kinds.\nconst (\n\ta = iota\n\tb\n)\n\nvar V int\n",
			flagged: "all values in this set of constants are unused",
			fixed:   "package m\n\nvar V int\n",
		},
		{
			name:    "a type with methods would leave them without one",
			src:     "package m\n\ntype t struct{}\n\nfunc (t) String() string { return \"\" }\n",
			flagged: `type "t"`,
		},
		{
			name:    "a method receiver written through an alias",
			src:     "package m\n\ntype T struct{}\n\ntype a = T\n\nfunc (a) String() string { return \"\" }\n",
			flagged: `"a"`,
		},
		{
			name:    "a type only referring to itself",
			src:     "package m\n\ntype list struct{ next *list }\n\nvar V int\n",
			flagged: `"list"`,
			fixed:   "package m\n\nvar V int\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, map[string]string{"a.go": tc.src})
			pkg := f.check("")
			if pkg.Broken {
				t.Fatalf("the fixture does not type-check: %v", pkg.TypeErrors)
			}
			diags := analyze(t, newTestDriver(t, f), pkg, "unusedfunc")
			for i := range diags {
				if !strings.Contains(diags[i].Message, tc.flagged) {
					continue
				}
				checkDeletion(t, f, &diags[i], tc.fixed)
				return
			}
			t.Fatalf("nothing flags %q: %q", tc.flagged, describe(diags))
		})
	}
}

func checkDeletion(t *testing.T, f *fixture, d *Diagnostic, want string) {
	t.Helper()
	if want == "" {
		if len(d.Fixes) != 0 {
			t.Errorf("offered %+v", d.Fixes)
		}
		return
	}
	if len(d.Fixes) == 0 {
		t.Fatalf("%q has no fix", d.Message)
	}
	got := applyFix(t, d.File, d.Fixes[0])
	if got != want {
		t.Errorf("fixed content:\n%q\nwant:\n%q", got, want)
	}
	if formatted, err := format.Source([]byte(got)); err != nil || string(formatted) != got {
		t.Errorf("not gofmt-formatted (%v):\n%s", err, got)
	}
	writeFixtureFile(t, f.root, "a.go", got)
	f.load()
	if pkg := f.check(""); pkg.Broken {
		t.Errorf("fixed content does not type-check: %v\n%s", pkg.TypeErrors, got)
	}
}

func TestAnalyze_IotaConstantsInUseStay(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "one of the set is used",
			analyzer: "unusedfunc",
			src:      "package m\n\nconst (\n\ta = iota\n\tb\n)\n\nvar V = b\n",
		},
		{
			name:     "one of the set is exported",
			analyzer: "unusedfunc",
			src:      "package m\n\nconst (\n\ta = iota\n\tB\n)\n",
		},
	})
}
