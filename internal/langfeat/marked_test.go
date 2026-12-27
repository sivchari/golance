package langfeat_test

import (
	"context"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// cursorMark places the cursor in a marked source; selStart and selEnd
// delimit a selection instead.
const (
	cursorMark = "‸"
	selStart   = "⟪"
	selEnd     = "⟫"
)

// unmark removes the cursor or selection markers from src, returning the
// clean source and the byte offsets they stood at. ok is false if src has
// no marker.
func unmark(src string) (clean string, start, end int, ok bool) {
	if i := strings.Index(src, cursorMark); i >= 0 {
		return src[:i] + src[i+len(cursorMark):], i, i, true
	}
	i := strings.Index(src, selStart)
	if i < 0 {
		return src, 0, 0, false
	}
	src = src[:i] + src[i+len(selStart):]
	j := strings.Index(src, selEnd)
	if j < 0 {
		return src, 0, 0, false
	}
	return src[:j] + src[j+len(selEnd):], i, j, true
}

// writeModule writes files (slash-separated paths relative to the module
// root) into a fresh module named example.com/m and returns its root.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	if _, ok := files["go.mod"]; !ok {
		writeFile(t, filepath.Join(root, "go.mod"), "module example.com/m\n\ngo 1.26\n")
	}
	for name, content := range files {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), content)
	}
	return root
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// moduleEngine builds a check.Engine over the module at root.
func moduleEngine(t *testing.T, root string) *check.Engine {
	t.Helper()
	reader := overlay.New()
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	src := check.NewGraphSource(snap, reader)
	depFset := token.NewFileSet()
	depCache := typecheck.NewCache()
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depExp := depexport.NewCache(testCAS, depMeta, depcheck.NewProvider(depMeta, depcheck.Options{}), depexport.Options{})
	imp := func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(depFset, nil, depExp, depCache)
	}
	engine := check.New(src, reader, imp, check.Options{})
	t.Cleanup(engine.Stop)
	return engine
}

func checkModuleFile(t *testing.T, engine *check.Engine, path string) *check.CheckedPackage {
	t.Helper()
	cp, err := engine.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get(%s): %v", path, err)
	}
	return cp
}
