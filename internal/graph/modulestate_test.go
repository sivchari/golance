package graph

import (
	"os"
	"path/filepath"
	"testing"
)

// A module file changed between the load and the save of its result must not
// be recorded as what that result was loaded from.
func TestLoadCache_RejectsModuleFileChangedSinceTheLoad(t *testing.T) {
	root := t.TempDir()
	withTestCacheDir(t)
	goMod := filepath.Join(root, "go.mod")
	for path, content := range map[string]string{
		goMod:                       "module example.com/changed\n\ngo 1.26\n",
		filepath.Join(root, "a.go"): "package changed\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	patterns := []string{"./..."}
	snap, err := Load(Options{Dir: root}, patterns...)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if err := os.WriteFile(goMod, []byte("module example.com/changed\n\ngo 1.26\n\n// changed\n"), 0o600); err != nil {
		t.Fatalf("rewrite go.mod: %v", err)
	}
	if err := SaveCache(root, patterns, nil, snap); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	if _, ok := LoadCacheFor(t.Context(), Options{Dir: root}, patterns); ok {
		t.Error("LoadCacheFor = ok for packages loaded before go.mod changed, want a miss")
	}
}
