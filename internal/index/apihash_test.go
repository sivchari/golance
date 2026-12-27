package index

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// An edit which only moves declarations reindexes the edited package alone,
// however far down the chain of importers reads them, and a changed
// declaration reindexes the importers as before.
func TestReindex_MovedDeclarations_ChecksTheEditedPackageAlone(t *testing.T) {
	const (
		pkgA = "example.com/shift/a"
		pkgB = "example.com/shift/b"
		pkgC = "example.com/shift/c"

		before = "package a\n\nfunc First() int {\n\treturn 1\n}\n\ntype T struct{}\n\nfunc (T) Later() int { return 2 }\n"
		moved  = "package a\n\nfunc First() int {\n\tn := 0\n\tn++\n\treturn n\n}\n\ntype T struct{}\n\nfunc (T) Later() int { return 2 }\n"
		grown  = moved + "\nfunc (T) Extra() {}\n"
	)
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/shift\n\ngo 1.26\n")
	writeFile(t, dir, "a/a.go", before)
	writeFile(t, dir, "b/b.go", "package b\n\nimport \"example.com/shift/a\"\n\nfunc Make() a.T { return a.T{} }\n")
	writeFile(t, dir, "c/c.go", "package c\n\nimport \"example.com/shift/b\"\n\nfunc Use() int { return b.Make().Later() }\n")

	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()
	if stats, err := Build(ctx, snap, db, cas, &Options{}); err != nil || stats.TypeChecked != 3 {
		t.Fatalf("Build = %+v, %v, want 3 packages checked", stats, err)
	}

	// The second and third edits are of content built before, so they read
	// what was recorded with it.
	for _, edit := range []struct {
		name, content string
		changed       []string
		typeChecked   int
	}{
		{"moved", moved, []string{pkgA}, 1},
		{"moved back", before, []string{pkgA}, 0},
		{"moved again", moved, []string{pkgA}, 0},
		{"a method added", grown, []string{pkgA, pkgB, pkgC}, 3},
	} {
		importer, err := db.GetUnit(ctx, store.Hash(pkgC))
		if err != nil {
			t.Fatalf("GetUnit(c): %v", err)
		}
		writeFile(t, dir, "a/a.go", edit.content)
		stats, err := ReindexPackages(ctx, snap, db, cas, []string{pkgA}, os.ReadFile, &Options{})
		if err != nil {
			t.Fatalf("%s: Reindex: %v", edit.name, err)
		}
		if !slices.Equal(stats.Changed, edit.changed) || stats.TypeChecked != edit.typeChecked {
			t.Errorf("%s: changed %v, %d checked, want %v, %d", edit.name, stats.Changed, stats.TypeChecked, edit.changed, edit.typeChecked)
		}
		after, err := db.GetUnit(ctx, store.Hash(pkgC))
		if err != nil {
			t.Fatalf("GetUnit(c): %v", err)
		}
		if got, want := after.BlobKey != importer.BlobKey, slices.Contains(edit.changed, pkgC); got != want {
			t.Errorf("%s: c's record changed = %v, want %v", edit.name, got, want)
		}
		for _, pkgPath := range []string{pkgB, pkgC} {
			stale, err := PackageChanged(ctx, snap, db, pkgPath, DefaultToolchainFingerprint(), "", false)
			if err != nil || stale {
				t.Errorf("%s: PackageChanged(%s) = %v, %v, want false", edit.name, pkgPath, stale, err)
			}
		}
	}
}
