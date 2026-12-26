package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestBuild_CgoWorkspaceIsNotIncomplete verifies packages using cgo, and
// packages using their C-derived types, are not indexed (and so not logged)
// as type-checked with errors.
func TestBuild_CgoWorkspaceIsNotIncomplete(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":       "module example.com/cgows\n\ngo 1.26\n",
		"cgo.go":       "package cgows\n\nimport \"C\"\n\n// Code is a fixture type.\ntype Code C.int\n\n// Failed is a fixture value.\nvar Failed = Code(5)\n\n// Next is a fixture function.\nfunc Next(c Code) Code {\n\tif c == 0 {\n\t\treturn 1\n\t}\n\treturn c + 1\n}\n",
		"other/use.go": "package other\n\nimport \"example.com/cgows\"\n\n// V is a fixture value.\nvar V = cgows.Next(cgows.Code(7)) + 1\n",
	}
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	stats, err := Build(context.Background(), loadSnapshot(t, dir), openTestDB(t), openTestCAS(t), &Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.Processed != 2 || stats.Incomplete != 0 || stats.Errors != 0 {
		t.Errorf("Build stats = %+v, want 2 processed, none incomplete or failed", stats)
	}
}
