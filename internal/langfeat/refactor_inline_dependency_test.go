package langfeat_test

import (
	"context"
	"os"
	"testing"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

// Dependency implements langfeat.DependencyWorkspace.
func (w testWorkspace) Dependency(ctx context.Context, pkgPath string) (*langfeat.Dependency, error) {
	snap, err := graph.Load(graph.Options{Dir: w.root}, "./...")
	if err != nil {
		return nil, err
	}
	provider := depcheck.NewProvider(depcheck.NewGraphMetadataSource(snap), depcheck.Options{})
	dcp, err := provider.PackageWithBodies(ctx, pkgPath)
	if err != nil {
		return nil, err
	}
	fset := provider.FileSet()
	texts := map[string][]byte{}
	for _, f := range dcp.Files() {
		name := fset.PositionFor(f.FileStart, false).Filename
		if texts[name], err = os.ReadFile(name); err != nil {
			return nil, err
		}
	}
	module, goVersion := analysis.ModuleOf(dcp.Dir())
	return &langfeat.Dependency{
		Package:   check.FromSource(dcp.PkgPath(), dcp.Dir(), fset, dcp.Files(), dcp.Types(), dcp.Info(), texts),
		GoVersion: goVersion,
		Standard:  module == "std",
	}, nil
}

// CompilesWith implements langfeat.DependencyWorkspace.
func (w testWorkspace) CompilesWith(ctx context.Context, cp *check.CheckedPackage, path string, content []byte) (bool, error) {
	return w.engine.CompilesWith(ctx, cp, path, content)
}

// withDependency returns a module calling Twice of example.com/dep, a module
// of language version depVersion whose package dep holds files.
func withDependency(depVersion string, files map[string]string) map[string]string {
	out := map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
		"dep/go.mod": "module example.com/dep\n\ngo " + depVersion + "\n",
		"p/p.go":     "package p\n\nimport \"example.com/dep\"\n\nfunc F() int { return dep.⟪Twice⟫(2) }\n",
	}
	for name, content := range files {
		out["dep/"+name] = content
	}
	return out
}

func TestRefactorings_InlineCall_Dependency(t *testing.T) {
	const twice = "package dep\n\nfunc Double(n int) int { return n * 2 }\n\nfunc Twice(n int) int { return Double(n) }\n"
	const loop = "package dep\n\nfunc Twice(n int) (sum int) {\n\tfor range 2 {\n\t\tsum += n\n\t}\n\treturn sum\n}\n"
	runActionCases(t, []actionCase{
		{
			name: "standard library function calling exported names",
			kind: langfeat.KindInlineCall, run: true,
			files: one("package main\n\nimport \"strings\"\n\nfunc main() { println(strings.⟪Contains⟫(\"ab\", \"b\")) }\n"),
			want: map[string]string{
				"p/p.go": "package main\n\nimport \"strings\"\n\nfunc main() { println(strings.Index(\"ab\", \"b\") >= 0) }\n",
			},
		},
		{
			name:  "standard library body brings an import",
			kind:  langfeat.KindInlineCall,
			files: one("package p\n\nimport \"net/http\"\n\nfunc F(h http.Header) string { return h.⟪Get⟫(\"A\") }\n"),
			contains: map[string][]string{
				"p/p.go": {`"net/textproto"`, `return textproto.MIMEHeader(h).Get("A")`},
			},
		},
		{
			name:  "dependency function",
			kind:  langfeat.KindInlineCall,
			files: withDependency("1.26", map[string]string{"dep.go": twice}),
			want: map[string]string{
				"p/p.go": "package p\n\nimport \"example.com/dep\"\n\nfunc F() int { return dep.Double(2) }\n",
			},
		},
		{
			name: "dependency using an unexported name",
			kind: langfeat.KindInlineCall, absent: true,
			files: withDependency("1.26", map[string]string{
				"dep.go": "package dep\n\nfunc double(n int) int { return n * 2 }\n\nfunc Twice(n int) int { return double(n) }\n",
			}),
		},
		{
			name: "dependency using its internal package",
			kind: langfeat.KindInlineCall, absent: true,
			files: withDependency("1.26", map[string]string{
				"internal/x/x.go": "package x\n\nfunc Double(n int) int { return n * 2 }\n",
				"dep.go":          "package dep\n\nimport \"example.com/dep/internal/x\"\n\nfunc Twice(n int) int { return x.Double(n) }\n",
			}),
		},
		{
			// The go command keeps modules from requiring newer ones, which
			// leaves files that ask for an older language than their module.
			name: "dependency newer than the caller",
			kind: langfeat.KindInlineCall, absent: true,
			files:     withDependency("1.26", map[string]string{"dep.go": twice}),
			goVersion: "go1.24",
		},
		{
			name: "loop of a dependency older than per-iteration variables",
			kind: langfeat.KindInlineCall, absent: true,
			files: withDependency("1.21", map[string]string{
				"dep.go": "package dep\n\nfunc Twice(n int) (sum int) {\n\tfor i := 0; i < 2; i++ {\n\t\tsum += n\n\t}\n\treturn sum\n}\n",
			}),
		},
		{
			name:     "loop of a current dependency",
			kind:     langfeat.KindInlineCall,
			files:    withDependency("1.26", map[string]string{"dep.go": loop}),
			contains: map[string][]string{"p/p.go": {"for range 2"}},
		},
		{
			name: "file of a dependency built only for some targets",
			kind: langfeat.KindInlineCall, absent: true,
			files: withDependency("1.26", map[string]string{"dep.go": "//go:build !plan9\n\n" + twice}),
		},
	})
}
