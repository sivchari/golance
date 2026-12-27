package check

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/overlay"
)

func TestEngine_CompilesWith(t *testing.T) {
	const m = `package p

import (
	"strings"
	"unicode"
)

var v = 1

func A() string { return strings.ToUpper("a") }

func B() bool { return strings.HasPrefix("b", "b") && unicode.IsUpper('b') }

func C() int { return v }

type s struct{ ToUpper string }

func D() string { strings := s{}; return strings.ToUpper }
`
	with := func(imports, v, a, b string) string {
		return "package p\n\nimport (\n" + imports + ")\n\nvar v = " + v + "\n\n" +
			"func A() string { return " + a + " }\n\nfunc B() bool { return " + b + " }\n\n" +
			"func C() int { return v }\n\ntype s struct{ ToUpper string }\n\n" +
			"func D() string { strings := s{}; return strings.ToUpper }\n"
	}
	const (
		both = "\t\"strings\"\n\t\"unicode\"\n"
		upA  = `strings.ToUpper("a")`
		upB  = `strings.HasPrefix("b", "b") && unicode.IsUpper('b')`
	)

	var versions analysis.ModuleVersions
	e, root := newFixtureEngine(t, map[string]string{
		"go.mod": "module example.com/edit\n\ngo 1.21\n",
		"p/p.go": "package p\n\nfunc F() int { return G() }\n",
		"p/g.go": "package p\n\nfunc G() int { return 1 }\n",
		"m/m.go": m,
		"q/q.go": "package q\n\nfunc F() int { return 1 }\n\nfunc Broken() int { return \"\" }\n",
		// Dependencies can be imported once something imports them.
		"r/r.go": "package r\n\nimport (\n\t_ \"strings\"\n\t_ \"unicode\"\n)\n",
	}, overlay.New(), Options{GoVersion: versions.GoVersion})

	tests := []struct {
		name, file, content string
		want                bool
	}{
		{"an edit that type-checks", "p/p.go", "package p\n\nfunc F() int { return G() + 1 }\n", true},
		{"an edit that does not", "p/p.go", "package p\n\nfunc F() int { return G() + \"\" }\n", false},
		{"a local left unused", "p/p.go", "package p\n\nfunc F() int { x := G(); return 1 }\n", false},
		{"an import left unused", "p/p.go", "package p\n\nimport \"strings\"\n\nfunc F() int { return G() }\n", false},
		{"a new import that is used", "p/p.go", "package p\n\nimport \"strings\"\n\nfunc F() int { return len(strings.ToUpper(\"a\")) }\n", true},
		{"a newer language than the module's", "p/p.go", "package p\n\nfunc F() (n int) { for range 2 { n += G() }; return }\n", false},
		{"content that does not parse", "p/p.go", "package p\n\nfunc F( {}\n", false},
		{"an error the file had", "q/q.go", "package q\n\nfunc F() int { return 2 }\n\nfunc Broken() int { return \"\" }\n", true},
		{"a second error of the same kind", "q/q.go", "package q\n\nfunc F() int { return \"\" }\n\nfunc Broken() int { return \"\" }\n", false},
		{"an import an unchanged function still uses", "m/m.go", with(both, "1", upA, `unicode.IsUpper('b')`), true},
		{"an import only unchanged functions use", "m/m.go", with(both, "1", upA, upB+" && true"), true},
		{"the last use of an import removed", "m/m.go", with(both, "1", upA, `strings.HasPrefix("b", "b")`), false},
		{"an import removed from under an unchanged function", "m/m.go", with("\t\"strings\"\n", "1", upA+` + ""`, upB), false},
		{"a local named as the import is no use of it", "m/m.go", with(both, "1", `"A"`, `unicode.IsUpper('b')`), false},
		{"a variable typed otherwise than its users need", "m/m.go", with(both, `""`, upA, upB), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			cp, err := e.Get(context.Background(), path)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			// The second answer is the one kept from the first.
			for range 2 {
				got, err := e.CompilesWith(context.Background(), cp, path, []byte(tt.content))
				if err != nil || got != tt.want {
					t.Errorf("CompilesWith = %v, %v; want %v", got, err, tt.want)
				}
			}
		})
	}
}

func TestEngine_CompilesWith_ChangesOutsideBodies(t *testing.T) {
	const (
		header = "package p\n\n"
		a      = "func A() int { return 1 }\n\n"
		b      = "func B() int { return A() }\n\n"
		typ    = "type T struct{}\n\n"
		method = "func (T) M() {}\n\n"
		c      = "func C() { T{}.M() }\n\n"
		d      = "func D(s string) int { return len(s) }\n\n"
		broken = "func Broken() int { return \"\" }\n"
	)
	var versions analysis.ModuleVersions
	e, root := newFixtureEngine(t, map[string]string{
		"go.mod":     "module example.com/edit\n\ngo 1.21\n",
		"p/p.go":     header + a + b + typ + method + c + d + broken,
		"v/v.go":     "//go:build go1.22\n\npackage v\n\nfunc A() {\n\tfor range 2 {\n\t}\n}\n\nfunc B() {}\n",
		"len/len.go": "package len\n\nfunc F() int { return 1 }\n",
		"r/r.go":     "package r\n\nimport _ \"example.com/edit/len\"\n",
	}, overlay.New(), Options{GoVersion: versions.GoVersion})

	tests := []struct {
		name, file, content string
		want                bool
	}{
		{"a body", "p/p.go", header + "func A() int { return 2 }\n\n" + b + typ + method + c + d + broken, true},
		{"a result type its caller cannot take", "p/p.go", header + "func A() string { return \"\" }\n\n" + b + typ + method + c + d + broken, false},
		{"a parameter its caller does not pass", "p/p.go", header + "func A(int) int { return 1 }\n\n" + b + typ + method + c + d + broken, false},
		{"a type parameter its caller does not give", "p/p.go", header + "func A[P any]() int { return 1 }\n\n" + b + typ + method + c + d + broken, false},
		{"a receiver its caller cannot address", "p/p.go", header + a + b + typ + "func (*T) M() {}\n\n" + c + d + broken, false},
		{"the name of a called function", "p/p.go", header + "func Z() int { return 1 }\n\n" + b + typ + method + c + d + broken, false},
		{"a called function removed", "p/p.go", header + b + typ + method + c + d + broken, false},
		{"a called method removed", "p/p.go", header + a + b + typ + c + d + broken, false},
		{"the signature of a function nothing calls", "p/p.go", header + a + b + typ + method + "func C(...int) { T{}.M() }\n\n" + d + broken, true},
		{"the name of a function that had an error", "p/p.go", header + a + b + typ + method + c + d + "func Mended() int { return \"\" }\n", true},
		{"an import that hides a builtin", "p/p.go", header + "import \"example.com/edit/len\"\n\nfunc A() int { return len.F() }\n\n" + b + typ + method + c + d + broken, false},
		{"the language version of the file", "v/v.go", "package v\n\nfunc A() {\n\tfor range 2 {\n\t}\n}\n\nfunc B() { A() }\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			cp, err := e.Get(context.Background(), path)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			got, err := e.CompilesWith(context.Background(), cp, path, []byte(tt.content))
			if err != nil || got != tt.want {
				t.Errorf("CompilesWith = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestEngine_CompilesWith_Canceled(t *testing.T) {
	e, root := newFixtureEngine(t, map[string]string{
		"go.mod": "module example.com/edit\n\ngo 1.21\n",
		"p/p.go": "package p\n\nfunc F() int { return 1 }\n",
	}, overlay.New(), Options{})
	path := filepath.Join(root, "p", "p.go")
	cp, err := e.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	content := []byte("package p\n\nfunc F() int { return 2 }\n")
	if got, err := e.CompilesWith(ctx, cp, path, content); got || !errors.Is(err, context.Canceled) {
		t.Errorf("CompilesWith = %v, %v; want false, %v", got, err, context.Canceled)
	}
	// What a canceled request could not tell is not kept.
	if got, err := e.CompilesWith(context.Background(), cp, path, content); !got || err != nil {
		t.Errorf("CompilesWith = %v, %v; want true", got, err)
	}
}
