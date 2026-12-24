package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/store"
)

// TestBuild_PersistsEveryDependencyReachableFromRootsAndTests verifies the
// whole dependency closure — including what only a test file imports — is in
// the export data cache after Build, not just the roots' direct imports.
func TestBuild_PersistsEveryDependencyReachableFromRootsAndTests(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":    "module example.com/prefetch\n\ngo 1.26\n",
		"a.go":      "package prefetch\n\nimport \"strings\"\n\n// B is a fixture value.\nvar B strings.Builder\n",
		"a_test.go": "package prefetch\n\nimport \"testing\"\n\nfunc TestA(*testing.T) {}\n",
		"x_test.go": "package prefetch_test\n\nimport \"net/url\"\n\nvar _ url.URL\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap := loadSnapshot(t, dir)
	depCAS, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	if _, err := Build(context.Background(), snap, openTestDB(t), openTestCAS(t), &Options{DepCAS: depCAS}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	meta := depcheck.NewGraphMetadataSource(snap)
	reader := depexport.NewCache(depCAS, meta, depcheck.NewProvider(meta, depcheck.Options{}),
		depexport.Options{BuildFlagsFingerprint: snap.BuildFlagsFingerprint()})

	seen := map[string]bool{"unsafe": true}
	queue := []string{"strings", "testing", "net/url"}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if seen[path] {
			continue
		}
		seen[path] = true
		if _, ok, err := reader.ExportDataFromCache(path); err != nil || !ok {
			t.Errorf("ExportDataFromCache(%s): ok=%v err=%v, want a persisted blob", path, ok, err)
		}
		_, _, imports, ok := meta.Package(path)
		if !ok {
			t.Fatalf("meta.Package(%s): not found", path)
		}
		queue = append(queue, imports...)
	}
}
