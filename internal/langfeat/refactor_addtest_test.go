package langfeat_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// addTest is the case of adding a test for the function name.
func addTest(tc *actionCase, name string) actionCase {
	tc.kind, tc.title = langfeat.KindAddTest, "Add test for "+name
	return *tc
}

const addedAdd = `package p_test

import (
	"testing"

	"example.com/m/p"
)

func TestAdd(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		a    int
		b    int
		want int
	}{
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.Add(tt.a, tt.b)
			// TODO: update the condition below to compare got with tt.want.
			if true {
				t.Errorf("Add() = %v, want %v", got, tt.want)
			}
		})
	}
}
`

const withConstructor = `package p

import "time"

type T struct{ n int }

func New(n int) *T { return &T{n} }

func NewT(n int, d time.Duration) (*T, error) { return &T{n}, nil }

func (t T) Value(n int) int { return t.n‸ + n }
`

func TestRefactorings_AddTest(t *testing.T) {
	runActionCases(t, []actionCase{
		addTest(&actionCase{
			name:  "a new external test file",
			files: one("// Package p does things.\npackage p\n\nfunc Add(a, b int) int { return a + ‸b }\n"),
			want:  map[string]string{"p/p_test.go": addedAdd},
		}, "Add"),
		addTest(&actionCase{
			name:  "the copyright and build constraint come along",
			files: one("// Copyright 2026 Someone.\n\n//go:build !plan9\n\n// Package p does things.\npackage p\n\nfunc F()‸ {}\n"),
			want: map[string]string{"p/p_test.go": "// Copyright 2026 Someone.\n\n//go:build !plan9\n\npackage p_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/p\"\n)\n\n" +
				"func TestF(t *testing.T) {\n\ttests := []struct {\n\t\tname string // description of this test case\n\t}{\n\t\t// TODO: Add test cases.\n\t}\n" +
				"\tfor _, tt := range tests {\n\t\tt.Run(tt.name, func(t *testing.T) {\n\t\t\tp.F()\n\t\t})\n\t}\n}\n"},
		}, "F"),
		addTest(&actionCase{
			name:  "a final error result",
			files: one("package p\n\nfunc Div(a, b int) (int, error) {‸ return a / b, nil }\n"),
			contains: map[string][]string{"p/p_test.go": {
				"wantErr bool", "got, gotErr := p.Div(tt.a, tt.b)", "if !tt.wantErr {", `t.Errorf("Div() failed: %v", gotErr)`,
				`t.Fatal("Div() succeeded unexpectedly")`,
			}},
		}, "Div"),
		addTest(&actionCase{
			name:  "several results, the first of them errors",
			files: one("package p\n\nfunc Two() (error, int, error)‸ { return nil, 0, nil }\n"),
			contains: map[string][]string{"p/p_test.go": {
				"want    error", "want2   int", "got, got2, gotErr := p.Two()", `t.Errorf("Two() = %v, want %v", got2, tt.want2)`,
			}},
		}, "Two"),
		addTest(&actionCase{
			name:  "the receiver is built by NewT",
			files: one(withConstructor),
			contains: map[string][]string{"p/p_test.go": {
				"// Named input parameters for receiver constructor.", "d time.Duration", "func TestT_Value(t *testing.T)",
				"r, err := p.NewT(tt.n, tt.d)", `t.Fatalf("could not construct receiver type: %v", err)`,
				"// Named input parameters for target function.", "got := r.Value(tt.n2)",
			}},
		}, "Value"),
		addTest(&actionCase{
			name:     "a constructor under another name",
			files:    one("package p\n\ntype V struct{}\n\nfunc MakeV() V { return V{} }\n\nfunc (v *V) Reset()‸ {}\n"),
			contains: map[string][]string{"p/p_test.go": {"v := p.MakeV()", "v.Reset()"}},
		}, "Reset"),
		addTest(&actionCase{
			name:     "no constructor",
			files:    one("package p\n\ntype U struct{}\n\nfunc NewU() (U, int) { return U{}, 0 }\n\nfunc (u *U) Do()‸ {}\n"),
			contains: map[string][]string{"p/p_test.go": {"// TODO: construct the receiver type.", "var u p.U", "u.Do()"}},
		}, "Do"),
		addTest(&actionCase{
			name:     "a context comes from the test",
			files:    one("package p\n\nimport \"context\"\n\nfunc F(ctx context.Context, s string)‸ {}\n"),
			contains: map[string][]string{"p/p_test.go": {"p.F(t.Context(), tt.s)"}},
		}, "F"),
		addTest(&actionCase{
			name:      "a module too old for t.Context",
			files:     map[string]string{"go.mod": "module example.com/m\n\ngo 1.23\n", "p/p.go": "package p\n\nimport \"context\"\n\nfunc F(context.Context)‸ {}\n"},
			goVersion: "go1.23",
			contains:  map[string][]string{"p/p_test.go": {"\"context\"", "p.F(context.Background())"}},
		}, "F"),
		addTest(&actionCase{
			name:     "an unexported function is tested from inside",
			files:    one("package p\n\nfunc add(a int) int‸ { return a }\n"),
			contains: map[string][]string{"p/p_test.go": {"package p\n", "func Test_add(t *testing.T)", "got := add(tt.a)"}},
		}, "add"),
		addTest(&actionCase{
			name:     "an unexported type in the signature",
			files:    one("package p\n\ntype opt struct{}\n\nfunc Take(o opt)‸ {}\n"),
			contains: map[string][]string{"p/p_test.go": {"package p\n", "o opt", "Take(tt.o)"}},
		}, "Take"),
		addTest(&actionCase{
			name:     "a method of an unexported type",
			files:    one("package p\n\ntype hidden struct{}\n\nfunc (h hidden) Run()‸ {}\n"),
			contains: map[string][]string{"p/p_test.go": {"package p\n", "func Test_hidden_Run(", "var h hidden", "h.Run()"}},
		}, "Run"),
		addTest(&actionCase{
			name: "appended to a test file of the package",
			files: map[string]string{
				"p/p.go":      "package p\n\nimport str \"strings\"\n\nfunc Join(b *str.Builder)‸ {}\n",
				"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestOther(*testing.T) {}\n",
			},
			contains: map[string][]string{"p/p_test.go": {"str \"strings\"", "func TestOther(", "b *str.Builder", "\tJoin(tt.b)\n"}},
		}, "Join"),
		addTest(&actionCase{
			name: "appended to an external test file",
			files: map[string]string{
				"p/p.go":      "package p\n\nfunc F()‸ {}\n\nfunc G() {}\n",
				"p/p_test.go": "package p_test\n\nimport (\n\t\"testing\"\n\n\talias \"example.com/m/p\"\n)\n\nfunc TestF(*testing.T) { alias.G() }\n",
			},
			contains: map[string][]string{"p/p_test.go": {"func TestF(*testing.T)", "func TestF2(t *testing.T)", "alias.F()"}},
		}, "F"),
		addTest(&actionCase{
			name:     "parameters named like the fields of the case",
			files:    one("package p\n\nfunc F(name, want string, wantErr bool, t, tt, got int) (string, error)‸ { return name, nil }\n"),
			contains: map[string][]string{"p/p_test.go": {"name2    string", "got, gotErr := p.F(tt.name2, tt.want2, tt.wantErr2, tt.t, tt.tt, tt.got)"}},
		}, "F"),
		addTest(&actionCase{
			name:     "blank and variadic parameters",
			files:    one("package p\n\nimport \"time\"\n\ntype S struct{}\n\nfunc F(_ int, _ S, _ *S, _ time.Time, rest ...string)‸ {}\n"),
			contains: map[string][]string{"p/p_test.go": {"rest []string", "p.F(0, p.S{}, nil, time.Time{}, tt.rest...)"}},
		}, "F"),
		addTest(&actionCase{
			name:     "a command is tested from inside",
			files:    map[string]string{"p/p.go": "package main\n\nfunc Exported()‸ {}\n\nfunc main() {}\n"},
			contains: map[string][]string{"p/p_test.go": {"package main\n", "\tExported()\n"}},
		}, "Exported"),
		addTest(&actionCase{
			name:     "a package named like a variable of the test",
			files:    map[string]string{"p/p.go": "package tt\n\nfunc F()‸ {}\n"},
			contains: map[string][]string{"p/p_test.go": {"package tt_test\n", "\ttt.F()\n"}},
		}, "F"),
		{name: "a generic function", kind: langfeat.KindAddTest, absent: true, files: one("package p\n\nfunc F[T any](T)‸ {}\n")},
		{name: "a method of a generic type", kind: langfeat.KindAddTest, absent: true, files: one("package p\n\ntype L[T any] struct{}\n\nfunc (L[T]) Len()‸ {}\n")},
		{name: "init", kind: langfeat.KindAddTest, absent: true, files: one("package p\n\nfunc init()‸ {}\n")},
		{name: "outside a function", kind: langfeat.KindAddTest, absent: true, files: one("package p\n\nvar V‸ int\n")},
		{
			name: "in a test file", kind: langfeat.KindAddTest, absent: true, file: "p/p_test.go",
			files: map[string]string{"p/p.go": "package p\n", "p/p_test.go": "package p\n\nfunc helper()‸ {}\n"},
		},
		{
			name: "unexported, but the test file is external", kind: langfeat.KindAddTest, absent: true,
			files: map[string]string{"p/p.go": "package p\n\nfunc f()‸ {}\n", "p/p_test.go": "package p_test\n"},
		},
		{
			name: "an unexported type, but the test file is external", kind: langfeat.KindAddTest, absent: true,
			files: map[string]string{"p/p.go": "package p\n\ntype opt struct{}\n\nfunc F(opt)‸ {}\n", "p/p_test.go": "package p_test\n"},
		},
	})
}

// TestAddTest_GeneratedTestsRun covers what compiling cannot: the generated
// test passes until a case is added.
func TestAddTest_GeneratedTestsRun(t *testing.T) {
	tc := addTest(&actionCase{files: one(withConstructor)}, "Value")
	p := prepareActions(t, &tc)
	if len(p.actions) != 1 {
		t.Fatalf("offered %q", titles(p.actions))
	}
	changes, err := p.actions[0].Apply(t.Context())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	applyChanges(t, changes)
	cmd := exec.Command("go", "test", "-count=1", "-v", "./p")
	cmd.Dir = p.root
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestT_Value") {
		t.Errorf("go test: %v\n%s", err, out)
	}
}
