package rename

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

func TestLoad_SizesFollowTheArch(t *testing.T) {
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
	snap, err := graph.Load(graph.Options{Dir: root, Env: map[string]string{"GOARCH": "386"}}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	src := &Source{Snapshot: snap, ReadFile: os.ReadFile}

	prog, err := load(t.Context(), src, scan(src), map[string]bool{"example.com/sized": true}, &selection{all: true})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if len(prog.units) == 0 {
		t.Fatal("nothing was checked")
	}
	for _, u := range prog.units {
		if len(u.errs) != 1 {
			t.Errorf("%s: errors = %v, want 1 << 40 to overflow int", u.path, u.errs)
		}
	}
}
