package analysis

import (
	"path/filepath"
	"testing"
)

// The import graph lists cgo files among a package's sources. They cannot be
// checked from source: with them, analyzers meet expressions that have no
// type and the package's facts are lost.
func TestAnalyze_FactsFromCgoDependency(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"dep/log.go": "package dep\n\nimport \"fmt\"\n\nfunc Logf(format string, args ...any) { fmt.Printf(format, args...) }\n",
		"dep/cgo.go": "//go:build cgo\n\npackage dep\n\n// #include <stdlib.h>\nimport \"C\"\n\ntype info struct{ size uint64 }\n\nfunc size() *info {\n\tvar n C.ulonglong\n\treturn &info{size: uint64(n)}\n}\n",
		"a.go":       "package m\n\nimport \"" + fixtureModule + "/dep\"\n\nfunc F() { dep.Logf(\"%d\", \"x\") }\n",
	})
	dep := f.pkgs[fixtureModule+"/dep"]
	dep.GoFiles = []string{filepath.Join(dep.Dir, "cgo.go"), filepath.Join(dep.Dir, "log.go")}
	f.pkgs[dep.ImportPath] = dep

	diags := analyze(t, newTestDriver(t, f), f.check(""), "printf")
	assertDiagnostics(t, diags, []string{"5: " + fixtureModule + "/dep.Logf format %d has arg"})
}
