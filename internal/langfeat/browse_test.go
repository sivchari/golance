package langfeat_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

const browsed = `package p

import "strings"

// Max is the most.
const Max = 10

var a, b = 1, 2

var zero int

type T struct{ F int }

func (t *T) M() string { return strings.Repeat("x", Max) }

func gen[E any](e E) E { return e }

func init() {}

func local() {
	x := 1
	_ = x
}

func (t *T) m(b *strings.Builder) int { return t.F + b.Len() }

type I interface{ N() }

type u struct{}

func (u) Exported(i I) { i.N() }
`

// browsedAt checks a module holding browsed and returns the offset at the end
// of the first occurrence of at.
func browsedAt(t *testing.T) (*check.CheckedPackage, string, func(at string) int) {
	t.Helper()
	root := writeModule(t, map[string]string{"p/p.go": browsed})
	path := filepath.Join(root, "p", "p.go")
	cp := checkModuleFile(t, moduleEngine(t, root), path)
	return cp, path, func(at string) int {
		t.Helper()
		i := strings.Index(browsed, at)
		if i < 0 {
			t.Fatalf("%q is not in the source", at)
		}
		return i + len(at)
	}
}

func TestDocTargetAt(t *testing.T) {
	cp, path, at := browsedAt(t)
	for _, tc := range []struct{ name, at, title, symbol string }{
		{"the package clause", "package p", "package p", ""},
		{"an import", `import "str`, "package strings", ""},
		{"a package qualifier", "return strin", "package strings", ""},
		{"a function of another package", "strings.Rep", "func strings.Repeat", "Repeat"},
		{"a constant in use", `"x", Ma`, "const Max", "Max"},
		{"a type", "type T", "type T", "T"},
		{"a method", "func (t *T) M", "method (*T).M", "T.M"},
		{"a method of another package", "b.Le", "method strings.(*Builder).Len", "Builder.Len"},
		{"an interface method is listed with its type", "i.N", "method (I).N", "I"},
		{"an unexported method stands for its type", "func (t *T) m", "type T", "T"},
		{"a method of an unexported type", "func (u) Expo", "package p", ""},
		{"a field", "struct{ F", "package p", ""},
		{"an unexported variable", "var a, b", "package p", ""},
		{"a local", "_ = x", "package p", ""},
		{"init", "func ini", "package p", ""},
		{"inside a declaration, on no name", "const Max = 1", "const Max", "Max"},
		{"a predeclared name", "var zero int", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := langfeat.DocTargetAt(cp, path, at(tc.at))
			if tc.title == "" {
				if err == nil {
					t.Errorf("got %q, want no documentation", got.Title)
				}
				return
			}
			if err != nil {
				t.Fatalf("DocTargetAt: %v", err)
			}
			if got.Title != tc.title || got.Symbol != tc.symbol {
				t.Errorf("got %q (%q), want %q (%q)", got.Title, got.Symbol, tc.title, tc.symbol)
			}
		})
	}
}

func TestRenderDoc(t *testing.T) {
	files := []langfeat.SourceFile{{Name: "p.go", Content: []byte(browsed)}}
	for _, tc := range []struct{ symbol, heading string }{
		{"", "# package p"},
		{"Max", "## Max"},
		{"T", "## type T"},
		{"T.M", "### func (*T) M"},
	} {
		markdown, line, err := langfeat.RenderDoc("example.com/m/p", files, tc.symbol)
		if err != nil {
			t.Fatalf("RenderDoc(%q): %v", tc.symbol, err)
		}
		if got := strings.Split(string(markdown), "\n")[line]; got != tc.heading {
			t.Errorf("RenderDoc(%q) puts the cursor on %q, want %q:\n%s", tc.symbol, got, tc.heading, markdown)
		}
	}
	exported, _, err := langfeat.RenderDoc("example.com/m/p", files, "T")
	if err != nil {
		t.Fatalf("RenderDoc: %v", err)
	}
	if strings.Contains(string(exported), "func local") || !strings.Contains(string(exported), "Max is the most.") {
		t.Errorf("the exported documentation:\n%s", exported)
	}
}

func TestAssemblyTargetAt(t *testing.T) {
	cp, path, at := browsedAt(t)
	for _, tc := range []struct {
		at, name string
		ok       bool
	}{
		{"return strin", "M", true},
		{"func ini", "init", true},
		{"var a, b", "package initializer", true},
		{"var zero", "", false},
		{"func gen[E any](e E) E { ret", "", false},
		{"type T struct", "", false},
		{"const Max", "", false},
		{"package p", "", false},
	} {
		got, ok := langfeat.AssemblyTargetAt(cp, path, at(tc.at))
		if ok != tc.ok || ok && got.Name != tc.name {
			t.Errorf("at %q: got %q, %v; want %q, %v", tc.at, got.Name, ok, tc.name, tc.ok)
		}
	}
}

func TestFilterAssembly(t *testing.T) {
	output := "# example.com/m/p\n" +
		"example.com/m/p.F STEXT size=1\n\t0x0000 00000 (/src/p.go:3)\tTEXT\texample.com/m/p.F(SB)\n\t0x0000 00000 (/src/p.go:4)\tRET\n" +
		"example.com/m/p.F.func1 STEXT size=1\n\t0x0000 00000 (/src/p.go:4)\tTEXT\texample.com/m/p.F.func1(SB)\n" +
		"example.com/m/p.G STEXT size=1\n\t0x0000 00000 (/src/p.go:9)\tTEXT\texample.com/m/p.G(SB)\n\t0x0000 00000 (/src/p.go:4)\tCALL\tinlined\n" +
		"example.com/m/p.H STEXT size=1\n\t0x0000 00000 (/src/other.go:3)\tTEXT\texample.com/m/p.H(SB)\n" +
		"go:cuinfo.producer.p SDWARFCUINFO dupok size=0\n\t0x0000 72\n" +
		"example.com/m/p.init STEXT size=1\n\t0x0000 00000 (/src/p.go:1)\tTEXT\texample.com/m/p.init(SB)\n"
	got := string(langfeat.FilterAssembly([]byte(output), &langfeat.AssemblyTarget{File: "/src/p.go", From: 3, To: 5}))
	for _, want := range []string{"p.F STEXT", "RET", "p.F.func1 STEXT"} {
		if !strings.Contains(got, want) {
			t.Errorf("the listing lacks %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"p.G ", "p.H ", "p.init ", "cuinfo"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("the listing holds %q:\n%s", unwanted, got)
		}
	}
	initializer := string(langfeat.FilterAssembly([]byte(output), &langfeat.AssemblyTarget{File: "/src/p.go", From: 6, To: 6, Initializer: true}))
	if !strings.Contains(initializer, "p.init STEXT") || strings.Contains(initializer, "p.F ") {
		t.Errorf("the initializer listing:\n%s", initializer)
	}
}

// Documentation is rendered without test files, so nothing declared in one
// is offered.
func TestDocTargetAt_TestFiles(t *testing.T) {
	const (
		internalTest = "package p\n\nfunc Helper() int { return Max }\n"
		externalTest = "package p_test\n\nimport \"example.com/m/p\"\n\nfunc Other() int { return p.Max }\n"
		onlyTest     = "package q_test\n"
	)
	root := writeModule(t, map[string]string{"p/p.go": browsed, "p/p_test.go": internalTest, "p/x_test.go": externalTest, "q/x_test.go": onlyTest})
	engine := moduleEngine(t, root)
	for _, tc := range []struct{ name, file, src, at, title string }{
		{"a test helper stands for the package", "p/p_test.go", internalTest, "func Help", "package p"},
		{"a documented constant used by a test", "p/p_test.go", internalTest, "return Ma", "const Max"},
		{"a constant used by an external test", "p/x_test.go", externalTest, "p.Ma", "const p.Max"},
		{"an external test helper", "p/x_test.go", externalTest, "func Oth", "package p"},
		{"an external test package", "p/x_test.go", externalTest, "package p_te", "package p"},
		{"an external test of no package", "q/x_test.go", onlyTest, "package q_te", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.file)
			cp := checkModuleFile(t, engine, path)
			got, err := langfeat.DocTargetAt(cp, path, strings.Index(tc.src, tc.at)+len(tc.at))
			if tc.title == "" {
				if err == nil {
					t.Errorf("got %q, want no documentation", got.Title)
				}
				return
			}
			if err != nil {
				t.Fatalf("DocTargetAt: %v", err)
			}
			if got.Title != tc.title {
				t.Errorf("got %q, want %q", got.Title, tc.title)
			}
		})
	}
}
