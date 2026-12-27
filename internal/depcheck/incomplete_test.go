package depcheck

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

const (
	incompleteBrokenPkgPath  = "example.com/incompletefixture/broken"
	incompleteCleanPkgPath   = "example.com/incompletefixture/clean"
	incompleteOuterPkgPath   = "example.com/incompletefixture/outer"
	incompleteMissingPkgPath = "example.com/incompletefixture/missing"
)

// incompleteFixtureMetadataSource reports three packages sharing one
// directory: "broken", which imports an import path this source does not
// know at all (standing in for a transiently-unresolvable transitive
// dependency); "clean", which imports nothing; and "outer", which imports
// "broken" but has no unresolved import of its own — for exercising
// CheckedPackage.Incomplete's direct-error and transitive-propagation
// cases independently.
type incompleteFixtureMetadataSource struct {
	dir string
}

func (m incompleteFixtureMetadataSource) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	switch pkgPath {
	case incompleteBrokenPkgPath:
		return m.dir, []string{filepath.Join(m.dir, "broken.go")}, []string{incompleteMissingPkgPath}, true
	case incompleteCleanPkgPath:
		return m.dir, []string{filepath.Join(m.dir, "clean.go")}, nil, true
	case incompleteOuterPkgPath:
		return m.dir, []string{filepath.Join(m.dir, "outer.go")}, []string{incompleteBrokenPkgPath}, true
	default:
		return "", nil, nil, false
	}
}

func writeIncompleteFixture(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		"broken.go": "package broken\n\nimport \"example.com/incompletefixture/missing\"\n\n// V references the unresolvable import.\nvar V = missing.V\n",
		"clean.go":  "package clean\n\n// V is an ordinary exported value.\nvar V = 1\n",
		"outer.go":  "package outer\n\nimport _ \"example.com/incompletefixture/broken\"\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// TestCheckedPackage_Incomplete covers a package with an import that cannot be
// resolved, which is still checked, and one that only imports such a package:
// it has no type error of its own, so only propagation marks it incomplete.
func TestCheckedPackage_Incomplete(t *testing.T) {
	dir := t.TempDir()
	writeIncompleteFixture(t, dir)
	for name, tt := range map[string]struct {
		path string
		want bool
	}{
		"unresolved import":         {incompleteBrokenPkgPath, true},
		"no unresolved import":      {incompleteCleanPkgPath, false},
		"imports an incomplete one": {incompleteOuterPkgPath, true},
	} {
		t.Run(name, func(t *testing.T) {
			cp, err := NewProvider(incompleteFixtureMetadataSource{dir: dir}, Options{}).Package(context.Background(), tt.path)
			if err != nil {
				t.Fatalf("Package(%s): %v", tt.path, err)
			}
			if cp.Incomplete() != tt.want || cp.Types() == nil {
				t.Errorf("Incomplete() = %v, Types() = %v, want %v and a package", cp.Incomplete(), cp.Types(), tt.want)
			}
		})
	}
}
