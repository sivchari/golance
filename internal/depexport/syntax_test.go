package depexport

import (
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

// TestCache_ExportData_DoesNotRetryAPackageItCannotBuild covers a dependency
// whose check fails on what its sources hold: neither it nor what imports it
// is checked again.
func TestCache_ExportData_DoesNotRetryAPackageItCannotBuild(t *testing.T) {
	const lib, base = "example.com/lib", "example.com/lib/base"
	root := replaceModule(t)
	meta := loadDir(t, root)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	// Its files are not read to key them, only to check them.
	cache := NewCache(newTestCAS(t), meta, provider, Options{GOModCache: root})
	reads := 0
	cache.ReadThrough(func(path string) ([]byte, error) {
		if filepath.Base(path) == "base.go" {
			reads++
			panic("a source no check gets through")
		}
		return os.ReadFile(filepath.Clean(path))
	})

	export := func() {
		t.Helper()
		if _, complete, ok, err := cache.ExportDataComplete(lib); err != nil || !ok || complete {
			t.Errorf("ExportDataComplete(%s) = complete %v, ok %v, err %v; want an incomplete result", lib, complete, ok, err)
		}
		if _, _, err := cache.ExportData(base); err == nil {
			t.Errorf("ExportData(%s) succeeded, want the failure", base)
		}
	}
	export()
	checked := provider.Checked()
	export()

	if reads != 1 {
		t.Errorf("read base.go %d times, want once", reads)
	}
	if n := provider.Checked(); n != checked {
		t.Errorf("checked %d packages again, want none", n-checked)
	}
}

// TestCache_ExportData_SyntaxTheParserDoesNotKnow covers a dependency holding
// what this parser cannot read, as one written for a newer Go may: what it
// declares is served, to its importers too, and it is not checked again.
func TestCache_ExportData_SyntaxTheParserDoesNotKnow(t *testing.T) {
	const lib, mid = "example.com/lib", "example.com/lib/mid"
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.26\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ./lib\n",
		"app.go":     "package app\n\nimport \"example.com/lib/mid\"\n\nvar V = mid.V\n",
		"lib/go.mod": "module example.com/lib\n\ngo 1.26\n",
		// No Go parses the body: a parser that loses its place in it does not
		// find what follows.
		"lib/lib.go":     "package lib\n\nfunc sum(v [2]int) int { return v[0] + v[1] }\n\nfunc Unparsable() int {\n\treturn sum(={1, 2})\n}\n\n// Status is declared after it.\ntype Status string\n",
		"lib/mid/mid.go": "package mid\n\nimport \"example.com/lib\"\n\nvar V lib.Status\n",
	})
	meta := loadDir(t, root)
	cas := newTestCAS(t)

	first := freshCache(cas, meta)
	if got := underlyingOf(t, mustExport(t, first, mid), mid, "V"); got != "string" {
		t.Errorf("mid.V = %s, want the string lib declares", got)
	}
	fset := token.NewFileSet()
	pkg, err := typecheck.ReadExport(mustExport(t, first, lib), fset, lib, typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport(%s): %v", lib, err)
	}
	for name, line := range map[string]int{"Unparsable": 5, "Status": 10} {
		obj := pkg.Scope().Lookup(name)
		if obj == nil {
			t.Fatalf("%s.%s not found", lib, name)
		}
		if got := fset.Position(obj.Pos()).Line; got != line {
			t.Errorf("%s at line %d, want %d", name, got, line)
		}
	}

	provider := depcheck.NewProvider(meta, depcheck.Options{})
	again := NewCache(cas, meta, provider, Options{})
	for _, path := range []string{lib, mid} {
		if _, complete, ok, err := again.ExportDataComplete(path); err != nil || !ok || complete {
			t.Errorf("ExportDataComplete(%s) = complete %v, ok %v, err %v; want an incomplete result", path, complete, ok, err)
		}
	}
	if n := provider.Checked(); n != 0 {
		t.Errorf("checked %d packages again, want none", n)
	}
}
