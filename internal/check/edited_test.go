package check

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/overlay"
)

func TestEngine_CompilesWith(t *testing.T) {
	var versions analysis.ModuleVersions
	e, root := newFixtureEngine(t, map[string]string{
		"go.mod": "module example.com/edit\n\ngo 1.21\n",
		"p/p.go": "package p\n\nfunc F() int { return G() }\n",
		"p/g.go": "package p\n\nfunc G() int { return 1 }\n",
		"q/q.go": "package q\n\nfunc F() int { return 1 }\n\nfunc Broken() int { return \"\" }\n",
		// Dependencies can be imported once something imports them.
		"r/r.go": "package r\n\nimport _ \"strings\"\n",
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
