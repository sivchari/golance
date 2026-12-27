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
