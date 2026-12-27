package index

import (
	"context"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// The set of packages without export data follows a reindex that withholds one
// and one that writes it again.
func TestReindex_WithheldSetFollowsTheExport(t *testing.T) {
	const pkgA = "example.com/app/a"

	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "a/a.go", "package a\n\nfunc F() {}\n")
	_, db, cas := buildReplaced(t, dir, &Options{})
	if n := db.Withheld().Len(); n != 0 {
		t.Fatalf("Withheld().Len() after Build = %d, want 0", n)
	}
	reindex := func(t *testing.T, src string) {
		t.Helper()
		writeFile(t, dir, "a/a.go", src)
		if _, err := ReindexPackages(context.Background(), loadSnapshot(t, dir), db, cas, []string{pkgA}, readFileDisk, &Options{}); err != nil {
			t.Fatalf("Reindex: %v", err)
		}
	}

	t.Run("withholds", func(t *testing.T) {
		withholdExport(t, pkgA)
		reindex(t, "package a\n\nfunc F(int) {}\n")
		if set := db.Withheld(); set.Len() != 1 || !set.Has(store.Hash(pkgA)) {
			t.Errorf("Withheld() holds %d units, %s among them: %v; want it alone", set.Len(), pkgA, set.Has(store.Hash(pkgA)))
		}
	})
	t.Run("heals", func(t *testing.T) {
		reindex(t, "package a\n\nfunc F(string) {}\n")
		if n := db.Withheld().Len(); n != 0 {
			t.Errorf("Withheld().Len() = %d, want 0", n)
		}
	})
}
