package index

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

const (
	pkgReplacedUse = "example.com/app/use"
)

// replacedModule writes a module replacing a dependency with a directory
// inside it: use imports the dependency, which imports a package of its own,
// and top only imports use.
func replacedModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n")
	writeFile(t, dir, "dep/go.mod", "module example.com/dep\n\ngo 1.26\n")
	writeFile(t, dir, "dep/dep.go", "package dep\n\nimport \"example.com/dep/inner\"\n\ntype T struct{ In inner.N }\n")
	writeFile(t, dir, "dep/inner/inner.go", "package inner\n\ntype N struct{}\n")
	writeFile(t, dir, "use/use.go", "package use\n\nimport \"example.com/dep\"\n\nfunc New() dep.T { return dep.T{} }\n")
	writeFile(t, dir, "top/top.go", "package top\n\nimport \"example.com/app/use\"\n\nvar V = use.New()\n")
	writeFile(t, dir, "leaf/leaf.go", "package leaf\n\nimport \"strings\"\n\nvar V = strings.ToUpper(\"a\")\n")
	return dir
}

func buildReplaced(t *testing.T, dir string, opts *Options) (*graph.Snapshot, *store.DB, *store.CAS) {
	t.Helper()
	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)
	if _, err := Build(context.Background(), snap, db, cas, opts); err != nil {
		t.Fatalf("Build: %v", err)
	}
	return snap, db, cas
}

func stalePackages(t *testing.T, snap *graph.Snapshot, db *store.DB, relative bool) []string {
	t.Helper()
	stale, whole, _, err := CompareStale(context.Background(), snap, db, DefaultToolchainFingerprint(), "", relative)
	if err != nil {
		t.Fatalf("CompareStale: %v", err)
	}
	if whole {
		t.Fatal("CompareStale reports the whole database stale")
	}
	return stale
}

func exportChanged(t *testing.T, snap *graph.Snapshot, db *store.DB) bool {
	t.Helper()
	changed, err := PackageExportChanged(context.Background(), snap, db, pkgReplacedUse, DefaultToolchainFingerprint(), "", false)
	if err != nil {
		t.Fatalf("PackageExportChanged: %v", err)
	}
	return changed
}

// A replaced module can be edited between two sessions without any file of
// the packages importing it changing.
func TestRevalidateStale_ReplacedDependencyChange(t *testing.T) {
	tests := []struct {
		name, file, content string
	}{
		{"direct import", "dep/dep.go", "package dep\n\nimport \"example.com/dep/inner\"\n\ntype T struct{ In inner.N }\n\nfunc (T) Added() {}\n"},
		{"import of the dependency", "dep/inner/inner.go", "package inner\n\ntype N struct{}\n\nfunc (N) Added() {}\n"},
		{"file added", "dep/more.go", "package dep\n\nfunc Added() {}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := replacedModule(t)
			snap, db, cas := buildReplaced(t, dir, &Options{})
			if stale := stalePackages(t, snap, db, false); len(stale) != 0 {
				t.Fatalf("stale right after Build = %v, want none", stale)
			}

			writeFile(t, dir, tt.file, tt.content)
			next := loadSnapshot(t, dir)

			if stale := stalePackages(t, next, db, false); !slices.Equal(stale, []string{pkgReplacedUse}) {
				t.Errorf("stale after editing %s = %v, want [%s]", tt.file, stale, pkgReplacedUse)
			}
			changed, err := PackageChanged(context.Background(), next, db, pkgReplacedUse, DefaultToolchainFingerprint(), "", false)
			if err != nil {
				t.Fatalf("PackageChanged: %v", err)
			}
			if !changed {
				t.Errorf("PackageChanged(%s) = false, want true", pkgReplacedUse)
			}
			if exportChanged(t, next, db) {
				t.Errorf("PackageExportChanged(%s) = true, want the export data still usable", pkgReplacedUse)
			}

			stats, err := ReindexPackages(context.Background(), next, db, cas, []string{pkgReplacedUse}, readFileDisk, &Options{})
			if err != nil {
				t.Fatalf("Reindex: %v", err)
			}
			if stats.TypeChecked == 0 {
				t.Error("Reindex type-checked nothing, want the package built against the edited dependency")
			}
			if stale := stalePackages(t, next, db, false); len(stale) != 0 {
				t.Errorf("stale after Reindex = %v, want none", stale)
			}
		})
	}
}

// An edit of the package itself counts whether or not it imports a replaced
// module.
func TestPackageExportChanged_OwnSourceChange(t *testing.T) {
	dir := replacedModule(t)
	snap, db, _ := buildReplaced(t, dir, &Options{})
	if exportChanged(t, snap, db) {
		t.Fatal("PackageExportChanged = true right after Build")
	}

	writeFile(t, dir, "use/use.go", "package use\n\nimport \"example.com/dep\"\n\nfunc New() dep.T { return dep.T{} }\n\nfunc Added() {}\n")

	if !exportChanged(t, snap, db) {
		t.Error("PackageExportChanged = false after editing the package, want true")
	}
}

// Another checkout of the same content shares the index.
func TestRevalidateStale_ReplacedDependencyInAnotherCheckout(t *testing.T) {
	_, db, _ := buildReplaced(t, replacedModule(t), &Options{RelativePaths: true})
	other := loadSnapshot(t, replacedModule(t))

	if stale := stalePackages(t, other, db, true); len(stale) != 0 {
		t.Errorf("stale in an identical checkout = %v, want none", stale)
	}
}

// A dependency file deleted since the graph was loaded makes its importers
// stale rather than failing the pass.
func TestRevalidateStale_ReplacedDependencyFileGone(t *testing.T) {
	dir := replacedModule(t)
	writeFile(t, dir, "dep/more.go", "package dep\n\nfunc More() {}\n")
	snap, db, _ := buildReplaced(t, dir, &Options{})
	if err := os.Remove(filepath.Join(dir, "dep", "more.go")); err != nil {
		t.Fatalf("remove more.go: %v", err)
	}

	if stale := stalePackages(t, snap, db, false); !slices.Equal(stale, []string{pkgReplacedUse}) {
		t.Errorf("stale = %v, want [%s]", stale, pkgReplacedUse)
	}
}

// treatAsModuleCache makes the directories under root count as the module
// cache's, whose content the unit keys take to be fixed by the path.
func treatAsModuleCache(t *testing.T, root string) {
	t.Helper()
	old := immutableDir
	immutableDir = func(dir string) bool { return underRoot(dir, root) || old(dir) }
	t.Cleanup(func() { immutableDir = old })
}

func underRoot(dir, root string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && filepath.IsLocal(rel)
}

// versionedModules writes a module requiring dep, which imports helper, each
// present in the two directories a module cache would hold for two versions.
func versionedModules(t *testing.T, dir, dep, helper string) {
	t.Helper()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n\nrequire (\n\texample.com/dep v0.0.0\n\texample.com/helper v0.0.0\n)\n\nreplace (\n\texample.com/dep => ./cache/dep-"+dep+"\n\texample.com/helper => ./cache/helper-"+helper+"\n)\n")
	for _, v := range []string{"one", "two"} {
		writeFile(t, dir, "cache/dep-"+v+"/go.mod", "module example.com/dep\n\ngo 1.26\n\nrequire example.com/helper v0.0.0\n")
		writeFile(t, dir, "cache/helper-"+v+"/go.mod", "module example.com/helper\n\ngo 1.26\n")
		writeFile(t, dir, "cache/dep-"+v+"/dep.go", "package dep\n\nimport \"example.com/helper\"\n\ntype T struct{ In helper.N }\n")
	}
	writeFile(t, dir, "cache/helper-one/helper.go", "package helper\n\ntype N struct{}\n")
	writeFile(t, dir, "cache/helper-two/helper.go", "package helper\n\ntype N struct{ Added int }\n")
}

// A module's new version is another directory, which no file of the packages
// importing it records.
func TestRevalidateStale_DependencyVersionChange(t *testing.T) {
	tests := []struct{ name, dep, helper string }{
		{"direct import", "two", "one"},
		{"import of the dependency", "one", "two"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			treatAsModuleCache(t, filepath.Join(dir, "cache"))
			versionedModules(t, dir, "one", "one")
			writeFile(t, dir, "use/use.go", "package use\n\nimport \"example.com/dep\"\n\nvar V = dep.T{}.In\n")
			snap, db, _ := buildReplaced(t, dir, &Options{})
			if stale := stalePackages(t, snap, db, false); len(stale) != 0 {
				t.Fatalf("stale right after Build = %v, want none", stale)
			}

			versionedModules(t, dir, tt.dep, tt.helper)
			next := loadSnapshot(t, dir)

			if stale := stalePackages(t, next, db, false); !slices.Equal(stale, []string{pkgReplacedUse}) {
				t.Errorf("stale = %v, want [%s]", stale, pkgReplacedUse)
			}
		})
	}
}

// A package sees the types its dependencies' API refers to, whether or not it
// imports the packages declaring them.
func TestReindex_TypeReachedThroughDependencyAPI(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "decl/decl.go", "package decl\n\ntype T struct{ F int }\n")
	writeFile(t, dir, "returns/returns.go", "package returns\n\nimport \"example.com/app/decl\"\n\nfunc New() decl.T { return decl.T{} }\n")
	writeFile(t, dir, "uses/uses.go", "package uses\n\nimport \"example.com/app/returns\"\n\nvar V = returns.New().F\n")
	writeFile(t, dir, "hides/hides.go", "package hides\n\nimport \"example.com/app/decl\"\n\nfunc N() any { return decl.T{} }\n")
	writeFile(t, dir, "apart/apart.go", "package apart\n\nimport \"example.com/app/hides\"\n\nvar V = hides.N()\n")
	_, db, cas := buildReplaced(t, dir, &Options{})
	blobKey := func(path string) uint64 {
		t.Helper()
		p, err := db.GetUnit(context.Background(), store.Hash(path))
		if err != nil {
			t.Fatalf("GetUnit(%s): %v", path, err)
		}
		return p.BlobKey
	}
	uses, apart := blobKey("example.com/app/uses"), blobKey("example.com/app/apart")

	writeFile(t, dir, "decl/decl.go", "package decl\n\ntype T struct{ G int }\n")
	if _, err := ReindexPackages(context.Background(), loadSnapshot(t, dir), db, cas, []string{"example.com/app/decl"}, readFileDisk, &Options{}); err != nil {
		t.Fatalf("Reindex: %v", err)
	}

	if blobKey("example.com/app/uses") == uses {
		t.Error("uses was not built again though the type its import returns changed")
	}
	if blobKey("example.com/app/apart") != apart {
		t.Error("apart was built again though no API it sees refers to the changed type")
	}
}
