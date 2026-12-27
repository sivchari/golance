package langfeat_test

import (
	"context"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// openFile loads file of testdata/module's pkgDir and returns its checked
// package, path and text.
func openFile(t *testing.T, pkgDir, file string) (cp *check.CheckedPackage, path string, text []byte) {
	t.Helper()
	cp, path = newCheckedPackage(t, overlay.New(), pkgDir, file)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return cp, path, text
}

// openAt is openFile with the offset of the cursor mark in at, a snippet of the
// file.
func openAt(t *testing.T, pkgDir, file, at string) (cp *check.CheckedPackage, path string, text []byte, offset int) {
	t.Helper()
	cp, path, text = openFile(t, pkgDir, file)
	snippet, mark, _, ok := unmark(at)
	if !ok {
		t.Fatalf("openAt: no cursor mark in %q", at)
	}
	return cp, path, text, mustIndex(t, text, snippet) + mark
}

// openWithProvider is openFile plus the depcheck.Provider the package's importer
// compiles dependencies with, as internal/server shares one between navigation
// and compilation, so that a dependency is checked once for both.
func openWithProvider(t *testing.T, pkgDir, file string) (cp *check.CheckedPackage, path string, text []byte, dp *depcheck.Provider) {
	t.Helper()
	engine, root, dp := newCheckEngine(t, overlay.New())
	path = filepath.Join(root, pkgDir, file)
	cp = checkModuleFile(t, engine, path)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return cp, path, text, dp
}

// newCheckedPackage loads testdata/module's pkgDir subpackage through a
// real check.Engine (graph.Load + typecheck) and returns its
// CheckedPackage along with the absolute path to file within pkgDir.
func newCheckedPackage(t *testing.T, reader overlay.FileReader, pkgDir, file string) (*check.CheckedPackage, string) {
	t.Helper()
	engine, root, _ := newCheckEngine(t, reader)
	path := filepath.Join(root, pkgDir, file)
	return checkModuleFile(t, engine, path), path
}

// newCheckedPackageOverlay is newCheckedPackage's counterpart for a file
// that exists only in the editor overlay, never on disk -- mirroring an LSP
// didOpen for a brand-new, unsaved buffer inside a known package directory
// (pkgDir). content is opened via reader.DidOpen before the engine ever
// resolves pkgDir's file set, matching production's didOpen-before-Get
// ordering (see internal/server's handleDidOpen), so the overlay-only file
// is already visible the first time Get lists candidates.
func newCheckedPackageOverlay(t *testing.T, reader *overlay.Overlay, pkgDir, file, content string) (*check.CheckedPackage, string) {
	t.Helper()
	engine, root, _ := newCheckEngine(t, reader)
	path := filepath.Join(root, pkgDir, file)
	reader.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:  uri.File(path),
			Text: content,
		},
	})
	return checkModuleFile(t, engine, path), path
}

// newCheckEngine builds the real check.Engine (graph.Load + typecheck) over
// testdata/module, and returns it with the module's absolute root and the
// provider its importer reads dependencies from.
func newCheckEngine(t *testing.T, reader overlay.FileReader) (*check.Engine, string, *depcheck.Provider) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	src := check.NewGraphSource(snap, reader)
	depFset := token.NewFileSet()
	depCache := typecheck.NewCache()
	depMeta := depcheck.NewGraphMetadataSource(snap)
	dp := depcheck.NewProvider(depMeta, depcheck.Options{})
	depExp := depexport.NewCache(testCAS, depMeta, dp, depexport.Options{})
	imp := func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(depFset, nil, depExp, depCache)
	}
	return check.New(src, reader, imp, check.Options{}), root, dp
}
