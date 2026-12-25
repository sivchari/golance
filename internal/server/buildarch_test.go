package server

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/store"
)

// prebuildIndexEnv is prebuildIndex for a configuration that sets env.
func prebuildIndexEnv(t *testing.T, root string, env map[string]string) {
	t.Helper()
	opts := graph.Options{Dir: root, Env: env}
	snap, err := graph.Load(opts, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	dbPath := configDBFile(root, opts.ConfigKey())
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)
}

// Sizes follow the architecture the editor's settings build for, in hover and
// in analyzers alike.
func TestSession_SizesFollowTheBuildArch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, map[string]string{
		"go.mod": "module example.com/narrow\n\ngo 1.26\n",
		"n/n.go": "package n\n\ntype Pair struct{ A, B int }\n\nfunc shift(x int) int { return x << 40 }\n\nvar _ = shift\n",
	})
	prebuildIndexEnv(t, root, map[string]string{"GOOS": "linux", "GOARCH": "386"})
	c := newSessionClient(t)
	c.call(protocol.MethodInitialize, fmt.Sprintf(`{"capabilities":{},`+
		`"initializationOptions":{"env":{"GOOS":"linux","GOARCH":"386"}},"workspaceFolders":%s}`, folderList(t, []string{root})))
	c.notify(protocol.MethodInitialized, `{}`)

	n := filepath.Join(root, "n", "n.go")
	c.open(n)
	c.awaitDiagnostic(n, "too small for shift")
	hover := c.call(protocol.MethodTextDocumentHover,
		fmt.Sprintf(`{"textDocument":{"uri":%q},"position":{"line":2,"character":6}}`, uri.File(n)))
	if !strings.Contains(string(hover), "size=8") {
		t.Errorf("hover = %s, want the size of two 32-bit ints", hover)
	}
}

// The check of a dependency from the editor's content is sized like any other.
func TestEngineImporter_UnsavedSourceSizesFollowTheArch(t *testing.T) {
	root := writeModule(t, map[string]string{
		"go.mod": "module example.com/narrow\n\ngo 1.26\n",
		"w/w.go": "package w\n\nimport \"unsafe\"\n\nconst Word = unsafe.Sizeof(uintptr(0))\n",
	})
	snap, err := graph.Load(graph.Options{Dir: root, Env: map[string]string{"GOARCH": "386"}}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	ov := overlay.New()
	graphSrc := check.NewGraphSource(snap, ov)
	// What setWorkspace sets, but for the engine behind root imports, which w
	// makes none of.
	ei := &engineImporter{
		depCache:   newDepCacheHolder(nil, nil, nil, func() bool { return true }),
		graphSrc:   graphSrc,
		rootExport: newRootExportSource(graphSrc, ov, func() *indexState { return nil }, false),
		unsaved:    newUnsavedAPI(ov),
	}

	// go/types leaves even "unsafe" to the importer.
	pkg, err := ei.checkSource(t.Context(), "example.com/narrow/w", ei.importer(t.Context()))
	if err != nil {
		t.Fatalf("checkSource: %v", err)
	}
	word, ok := pkg.Scope().Lookup("Word").(*types.Const)
	if !ok || word.Val().String() != "4" {
		t.Errorf("Word = %v, want the constant 4", word)
	}
}
