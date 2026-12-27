package index

import (
	"fmt"
	"go/token"
	"testing"

	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// cgoTestSourceReader returns a checkOnePackage readFile func backed by a
// fixed map, mirroring internal/depcheck/cgofile_test.go's own fixture
// shape without needing a real on-disk module.
func cgoTestSourceReader(files map[string]string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		src, ok := files[path]
		if !ok {
			return nil, fmt.Errorf("not found: %s", path)
		}
		return []byte(src), nil
	}
}

// TestCheckOnePackage_ChecksCgoFiles pins internal/index's counterpart to
// internal/depcheck's TestProvider_Package_ChecksCgoFiles: a file importing
// "C" is indexed, and a plain file may use what it declares.
func TestCheckOnePackage_ChecksCgoFiles(t *testing.T) {
	const pkgPath = "example.com/cgomix"
	readFile := cgoTestSourceReader(map[string]string{
		"plain.go": "package cgomix\n\n// Plain uses a name only the cgo file declares.\nfunc Plain(n _Cint) int { return 1 }\n",
		"cgo.go":   "package cgomix\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\n\ntype _Cint = C.int\n\n// FromCgo leans on cgo preprocessing this indexer never runs.\nfunc FromCgo() { C.free(nil) }\n",
	})

	fset := token.NewFileSet()
	imp := typecheck.NewImporter(fset, nil, nil, typecheck.NewCache())
	result, err := checkOnePackage(fset, imp, pkgPath, []string{"plain.go", "cgo.go"}, nil, readFile, "", false, "")
	if err != nil {
		t.Fatalf("checkOnePackage: %v", err)
	}
	if result.Incomplete {
		t.Errorf("result.Incomplete = true, want false: FirstError=%q", result.FirstError)
	}
	if len(result.Export) == 0 {
		t.Error("result.Export is empty, want a produced export")
	}
	assertIndexedNames(t, &result, "Plain", "FromCgo")
}

// TestCheckOnePackage_OnlyCgoFiles pins the all-cgo edge for internal/index's
// own unit-processing path: such a package is indexed like any other, so its
// dependents find its export data and its symbols are searchable.
func TestCheckOnePackage_OnlyCgoFiles(t *testing.T) {
	const pkgPath = "example.com/onlycgo"
	readFile := cgoTestSourceReader(map[string]string{
		"only.go": "package onlycgo\n\nimport \"C\"\n\nfunc F() { C.free(nil) }\n",
	})

	fset := token.NewFileSet()
	imp := typecheck.NewImporter(fset, nil, nil, typecheck.NewCache())
	result, err := checkOnePackage(fset, imp, pkgPath, []string{"only.go"}, nil, readFile, "", false, "")
	if err != nil {
		t.Fatalf("checkOnePackage: %v", err)
	}
	if result.Incomplete {
		t.Errorf("result.Incomplete = true, want false: FirstError=%q", result.FirstError)
	}
	if len(result.Export) == 0 {
		t.Error("result.Export is empty, want a produced export")
	}
	assertIndexedNames(t, &result, "F")
}

// assertIndexedNames fails t unless result indexes a definition of each of
// names.
func assertIndexedNames(t *testing.T, result *checkResult, names ...string) {
	t.Helper()
	view, err := store.NewView(result.Facts)
	if err != nil {
		t.Fatalf("store.NewView: %v", err)
	}
	defined := make(map[string]bool)
	for i := range view.SymbolCount() {
		sym, err := view.SymbolAt(i)
		if err != nil {
			t.Fatalf("SymbolAt(%d): %v", i, err)
		}
		defined[sym.Name()] = true
	}
	for _, name := range names {
		if !defined[name] {
			t.Errorf("facts lack a definition of %q", name)
		}
	}
}
