package graph

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func lookupFixture(t *testing.T) (root string, snap *Snapshot) {
	t.Helper()
	root = writeTree(t, map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.26\n",
		"a/a.go":        "package a\n",
		"excluded/x.go": "//go:build ignore\n\npackage excluded\n",
	})
	snap, err := Load(Options{Dir: root}, "./a")
	if err != nil {
		t.Fatal(err)
	}
	return root, snap
}

// TestLookup_FindsWhatTheSnapshotLacks looks up a package nothing loaded
// imports, and one there is none of.
func TestLookup_FindsWhatTheSnapshotLacks(t *testing.T) {
	root, snap := lookupFixture(t)
	if _, ok := snap.Package("sync"); ok {
		t.Fatal("fixture: sync is loaded already")
	}

	pkgs, err := new(Finder).Lookup(context.Background(), Options{Dir: root}, []string{"sync", "example.com/m/nosuch"})
	if err != nil {
		t.Fatal(err)
	}
	if p := pkgs["sync"]; p == nil || len(p.GoFiles) == 0 || !slices.Contains(p.Imports, "internal/race") {
		t.Errorf("sync = %+v, want its files and imports", p)
	}
	if _, ok := pkgs["internal/race"]; !ok {
		t.Error("an import of the looked up package is not in the result")
	}
	if p := pkgs["example.com/m/nosuch"]; p == nil || len(p.GoFiles) != 0 || len(p.Errors) == 0 {
		t.Errorf("nosuch = %+v, want no files and the go command's errors", p)
	}

	next := snap.With(pkgs)
	if p, ok := next.Package("sync"); !ok || p.Root {
		t.Errorf("sync in the extended snapshot = %+v, %v, want it, not a root", p, ok)
	}
	if _, ok := next.Package("example.com/m/nosuch"); ok {
		t.Error("a package without files was added")
	}
	if _, ok := snap.Package("sync"); ok {
		t.Error("With changed the snapshot it extends")
	}
	if again := next.With(pkgs); again != next {
		t.Error("With of nothing new returned another snapshot")
	}
}

// TestSnapshot_Keep carries looked up packages over to a reload, unless the
// module files they were resolved under have changed.
func TestSnapshot_Keep(t *testing.T) {
	root, snap := lookupFixture(t)
	pkgs, err := new(Finder).Lookup(context.Background(), Options{Dir: root}, []string{"sync"})
	if err != nil {
		t.Fatal(err)
	}
	extended := snap.With(pkgs)
	reload := func() *Snapshot {
		t.Helper()
		s, err := Load(Options{Dir: root}, "./a")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	if _, ok := reload().Keep(extended).Package("sync"); !ok {
		t.Error("a reload dropped a looked up package")
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/m\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := reload().Keep(extended).Package("sync"); ok {
		t.Error("a package looked up under other module files was kept")
	}
}

// TestCache_RoundTrip_PreservesPackageErrors keeps the go command's errors, and
// the workspace root they mention, in the cache.
func TestCache_RoundTrip_PreservesPackageErrors(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.26\n",
		"a/a.go":        "package a\n\nimport _ \"example.com/m/excluded\"\n",
		"excluded/x.go": "//go:build ignore\n\npackage excluded\n",
	})
	pkgs := map[string]*Package{"example.com/m/excluded": {
		ImportPath: "example.com/m/excluded",
		Errors:     []string{"build constraints exclude all Go files in " + filepath.Join(root, "excluded")},
	}}

	stored := toDiskPackages(pkgs, root)["example.com/m/excluded"].Errors
	if len(stored) != 1 || strings.Contains(stored[0], root) {
		t.Errorf("stored errors = %q, want them without the workspace root", stored)
	}
	elsewhere := t.TempDir()
	loaded := fromDiskPackages(toDiskPackages(pkgs, root), elsewhere)["example.com/m/excluded"].Errors
	want := []string{"build constraints exclude all Go files in " + filepath.Join(elsewhere, "excluded")}
	if !slices.Equal(loaded, want) {
		t.Errorf("loaded errors = %q, want %q", loaded, want)
	}
}
