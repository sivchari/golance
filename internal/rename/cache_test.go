package rename_test

import (
	"errors"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rename"
)

// lateImporter provides pkg only once ready, as a dependency not indexed yet
// does.
type lateImporter struct {
	pkg   *types.Package
	ready bool
}

func (i *lateImporter) Import(path string) (*types.Package, error) {
	return i.ImportFrom(path, "", 0)
}

func (i *lateImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	if !i.ready {
		return nil, errors.New("not indexed yet: " + path)
	}
	return i.pkg, nil
}

func TestAnalyze_ChecksAgainAfterAnError(t *testing.T) {
	const source = "package p\n\nimport \"example.com/dep\"\n\nfunc F() { dep.G() }\n"
	dir := t.TempDir()
	file := filepath.Join(dir, "p.go")
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	dep := types.NewPackage("example.com/dep", "dep")
	signature := types.NewSignatureType(nil, nil, nil, nil, nil, false)
	dep.Scope().Insert(types.NewFunc(token.NoPos, dep, "G", signature))
	dep.MarkComplete()
	importer := &lateImporter{pkg: dep}

	src := &rename.Source{
		Snapshot: &graph.Snapshot{Packages: map[string]*graph.Package{
			"example.com/p": {ImportPath: "example.com/p", Name: "p", Dir: dir, Root: true},
		}},
		ReadFile: os.ReadFile,
		Importer: importer,
		Cache:    &rename.Cache{},
	}
	defer src.Cache.Drop()
	seeds := []rename.Position{{File: file, Offset: strings.Index(source, "F()")}}

	var refused *rename.RefusalError
	if _, err := rename.Analyze(t.Context(), src, seeds, "H"); !errors.As(err, &refused) {
		t.Fatalf("Analyze without the dependency: error = %v, want a refusal", err)
	}
	importer.ready = true
	analysis, err := rename.Analyze(t.Context(), src, seeds, "H")
	if err != nil {
		t.Fatalf("Analyze with the dependency: %v", err)
	}
	if got := len(analysis.Edits[file]); got != 1 {
		t.Errorf("Analyze edits %d places, want 1", got)
	}
}
