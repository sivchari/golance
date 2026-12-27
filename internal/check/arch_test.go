package check

import (
	"context"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

func TestEngine_SizesFollowTheArch(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	for name, content := range map[string]string{
		"go.mod": "module example.com/sized\n\ngo 1.26\n",
		"a.go":   "package sized\n\nconst Big int = 1 << 40\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	reader := overlay.New()
	imp := Importer(func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(token.NewFileSet(), nil, nil, typecheck.NewCache())
	})
	e := New(NewGraphSource(snap, reader), reader, imp, Options{Arch: "386"})
	t.Cleanup(e.Stop)

	cp, err := e.Get(t.Context(), filepath.Join(root, "a.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if errs := cp.TypeErrors(); len(errs) != 1 {
		t.Errorf("Get: type errors = %v, want 1 << 40 to overflow int", errs)
	}

	// The check of a closed package against unsaved content.
	cp, err = e.CheckDetached(t.Context(), root, false)
	if err != nil {
		t.Fatalf("CheckDetached: %v", err)
	}
	if errs := cp.TypeErrors(); len(errs) != 1 {
		t.Errorf("CheckDetached: type errors = %v, want 1 << 40 to overflow int", errs)
	}
}
