package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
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
