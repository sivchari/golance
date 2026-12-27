package depexport

import (
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// writeTree writes files (path relative to root -> content) under root.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// replaceModule writes a workspace module that depends on a second module
// through a local replace directive: app -> lib -> lib/base.
func replaceModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":           "module example.com/app\n\ngo 1.26\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ./lib\n",
		"app.go":           "package app\n\nimport \"example.com/lib\"\n\n// S is a fixture value.\nvar S lib.Status\n",
		"lib/go.mod":       "module example.com/lib\n\ngo 1.26\n",
		"lib/lib.go":       "package lib\n\nimport \"example.com/lib/base\"\n\n// Status is a fixture type.\ntype Status base.Code\n",
		"lib/base/base.go": "package base\n\n// Code is a fixture type.\ntype Code string\n",
	})
	return root
}

func loadDir(t *testing.T, dir string) depcheck.MetadataSource {
	t.Helper()
	snap, err := graph.Load(graph.Options{Dir: dir, Offline: true}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	return depcheck.NewGraphMetadataSource(snap)
}

// freshCache returns a Cache sharing cas but nothing else with any other,
// the way a new session sees what an earlier one persisted.
func freshCache(cas *store.CAS, meta depcheck.MetadataSource) *Cache {
	return NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
}

func mustHit(t *testing.T, c *Cache, pkgPath string) []byte {
	t.Helper()
	data, ok, err := c.ExportDataFromCache(pkgPath)
	if err != nil {
		t.Fatalf("ExportDataFromCache(%s): %v", pkgPath, err)
	}
	if !ok {
		t.Fatalf("ExportDataFromCache(%s): miss, want a persisted blob", pkgPath)
	}
	return data
}

func mustExport(t *testing.T, c *Cache, pkgPath string) []byte {
	t.Helper()
	data, ok, err := c.ExportData(pkgPath)
	if err != nil || !ok {
		t.Fatalf("ExportData(%s): ok=%v err=%v", pkgPath, ok, err)
	}
	return data
}

func underlyingOf(t *testing.T, data []byte, pkgPath, name string) string {
	t.Helper()
	pkg, err := typecheck.ReadExport(data, token.NewFileSet(), pkgPath, typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport(%s): %v", pkgPath, err)
	}
	obj := pkg.Scope().Lookup(name)
	if obj == nil {
		t.Fatalf("%s.%s not found", pkgPath, name)
	}
	return types.TypeString(obj.Type().Underlying(), nil)
}

func TestCache_ExportData_PersistsLocalReplaceDependencyByContent(t *testing.T) {
	root := replaceModule(t)
	meta := loadDir(t, root)
	cas := newTestCAS(t)

	mustExport(t, freshCache(cas, meta), "example.com/lib")
	data := mustHit(t, freshCache(cas, meta), "example.com/lib")
	if got := underlyingOf(t, data, "example.com/lib", "Status"); got != "string" {
		t.Fatalf("Status underlying = %s, want string", got)
	}

	// Editing a transitive dependency changes what lib's blob says, so the
	// old blob must no longer answer for lib even though lib's own files are
	// untouched.
	writeTree(t, root, map[string]string{"lib/base/base.go": "package base\n\n// Code is a fixture type.\ntype Code int\n"})
	after := freshCache(cas, meta)
	if _, ok, err := after.ExportDataFromCache("example.com/lib"); err != nil || ok {
		t.Fatalf("ExportDataFromCache after editing lib/base: ok=%v err=%v, want a miss", ok, err)
	}
	if got := underlyingOf(t, mustExport(t, after, "example.com/lib"), "example.com/lib", "Status"); got != "int" {
		t.Fatalf("Status underlying after edit = %s, want int", got)
	}
}

func TestCache_ExportData_SameCacheSeesLocalReplaceEdit(t *testing.T) {
	root := replaceModule(t)
	meta := loadDir(t, root)
	c := freshCache(newTestCAS(t), meta)

	mustExport(t, c, "example.com/lib")
	writeTree(t, root, map[string]string{"lib/base/base.go": "package base\n\n// Code is a fixture type.\ntype Code int\n"})
	if got := underlyingOf(t, mustExport(t, c, "example.com/lib"), "example.com/lib", "Status"); got != "int" {
		t.Fatalf("Status underlying after edit = %s, want int", got)
	}
}

func TestCache_ExportData_PersistsTransitiveDependencies(t *testing.T) {
	meta := loadTestGraph(t)
	cas := newTestCAS(t)
	mustExport(t, freshCache(cas, meta), "strings")

	_, _, imports, ok := meta.Package("strings")
	if !ok || len(imports) == 0 {
		t.Fatalf("meta.Package(strings): ok=%v imports=%v", ok, imports)
	}
	reader := freshCache(cas, meta)
	for _, imp := range imports {
		if imp == "unsafe" {
			continue
		}
		mustHit(t, reader, imp)
	}
}

// versionedMetadata reports "top", importing "dep", with dep's directory
// chosen by the caller, standing in for two workspaces that select different
// versions of one module.
type versionedMetadata struct{ topDir, depDir string }

func (m versionedMetadata) Package(pkgPath string) (string, []string, []string, bool) {
	switch pkgPath {
	case "top":
		return m.topDir, []string{filepath.Join(m.topDir, "top.go")}, []string{"dep"}, true
	case "dep":
		return m.depDir, []string{filepath.Join(m.depDir, "dep.go")}, nil, true
	default:
		return "", nil, nil, false
	}
}

func TestCache_ExportData_KeyCapturesDependencyVersion(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"top/top.go": "package top\n\nimport \"dep\"\n\n// T is a fixture type.\ntype T dep.Code\n",
		"v1/dep.go":  "package dep\n\n// Code is a fixture type.\ntype Code string\n",
		"v2/dep.go":  "package dep\n\n// Code is a fixture type.\ntype Code int\n",
	})
	cas := newTestCAS(t)
	cacheFor := func(version string) *Cache {
		meta := versionedMetadata{topDir: filepath.Join(root, "top"), depDir: filepath.Join(root, version)}
		return NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{GOROOT: root})
	}

	mustExport(t, cacheFor("v1"), "top")
	v2 := cacheFor("v2")
	if _, ok, err := v2.ExportDataFromCache("top"); err != nil || ok {
		t.Fatalf("ExportDataFromCache with dep at v2: ok=%v err=%v, want a miss", ok, err)
	}
	if got := underlyingOf(t, mustExport(t, v2, "top"), "top", "T"); got != "int" {
		t.Fatalf("T underlying = %s, want int", got)
	}
}
