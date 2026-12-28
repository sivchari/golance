package index

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

func TestBuild_BodyEditAndRevert(t *testing.T) {
	dir := mutableTestModule(t)
	snap := loadSnapshot(t, dir)
	db, cas := openTestDB(t), openTestCAS(t)
	ctx := t.Context()
	build := func() Stats {
		t.Helper()
		stats, err := Build(ctx, snap, db, cas, &Options{})
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}

	path := filepath.Join(dir, "leaf", "leaf.go")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if first := build(); first.TypeChecked != 3 {
		t.Fatalf("cold build: TypeChecked = %d, want 3", first.TypeChecked)
	}
	before, err := db.GetUnit(ctx, store.Hash(pkgLeaf))
	if err != nil {
		t.Fatal(err)
	}

	// Only leaf should need checking when its exported API stays the same.
	edited := bytes.Replace(original, []byte(`"hello " + name`), []byte(`"hello " + name + "!"`), 1)
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	if stats := build(); stats.TypeChecked != 1 || stats.Processed != 1 || stats.Skipped != 2 {
		t.Errorf("body edit: TypeChecked, Processed, Skipped = %d, %d, %d, want 1, 1, 2", stats.TypeChecked, stats.Processed, stats.Skipped)
	}
	after, err := db.GetUnit(ctx, store.Hash(pkgLeaf))
	if err != nil {
		t.Fatal(err)
	}
	if after.ContentHash == before.ContentHash {
		t.Error("ContentHash unchanged after editing leaf.go")
	}
	if after.ExportHash != before.ExportHash {
		t.Error("ExportHash changed after a body-only edit")
	}

	// The original blob is still cached even though the database now points elsewhere.
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if stats := build(); stats.TypeChecked != 0 || stats.Processed != 1 {
		t.Errorf("revert: TypeChecked, Processed = %d, %d, want 0, 1", stats.TypeChecked, stats.Processed)
	}
}
