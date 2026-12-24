package check

import (
	"context"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// TestGet_CgoPackageHasNoDiagnostics pins that a workspace package using
// cgo is not reported as failing to import "C".
func TestGet_CgoPackageHasNoDiagnostics(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":   "module example.com/cgows\n\ngo 1.26\n",
		"cgo.go":   "package cgows\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\n\ntype handle = C.int\n\n// Free is a fixture function.\nfunc Free() { C.free(nil) }\n",
		"plain.go": "package cgows\n\n// Use is a fixture function.\nfunc Use(h handle) { Free() }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root, Offline: true}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	reader := overlay.New()
	meta := depcheck.NewGraphMetadataSource(snap)
	exports := depexport.NewCache(nil, meta, depcheck.NewProvider(meta, depcheck.Options{}), depexport.Options{})
	fset, cache := token.NewFileSet(), typecheck.NewCache()
	e := New(NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(fset, nil, exports, cache)
	}, Options{})
	t.Cleanup(func() { e.Stop() })

	cp, err := e.Get(context.Background(), filepath.Join(root, "plain.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, d := range Diagnostics(cp, reader) {
		t.Errorf("unexpected diagnostic: %+v", d)
	}
}
