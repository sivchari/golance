package index

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// TestCompareStale_ContentChangeDetectedWithoutWriting verifies that
// CompareStale detects a real content change made outside of Build, and does
// not itself write anything to db while doing so.
func TestCompareStale_ContentChangeDetectedWithoutWriting(t *testing.T) {
	dir := mutableTestModule(t)
	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	before, err := db.GetUnit(context.Background(), store.Hash(pkgLeaf))
	if err != nil {
		t.Fatalf("GetUnit(leaf): %v", err)
	}

	leafPath := filepath.Join(dir, "leaf", "leaf.go")
	edited := []byte("package leaf\n\n// Greeting is a friendly greeting.\ntype Greeting struct{ Message string }\n\n// Hello returns a Greeting for name.\nfunc Hello(name string) Greeting { return Greeting{Message: \"hi \" + name} }\n")
	if err := os.WriteFile(leafPath, edited, 0o600); err != nil {
		t.Fatalf("edit leaf.go: %v", err)
	}

	if stale := stalePackages(t, snap, db, false); !slices.Contains(stale, pkgLeaf) {
		t.Errorf("CompareStale() = %v, want it to include %s after editing leaf.go's content", stale, pkgLeaf)
	}

	after, err := db.GetUnit(context.Background(), store.Hash(pkgLeaf))
	if err != nil {
		t.Fatalf("GetUnit(leaf) after CompareStale: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("UnitPointer changed after CompareStale: before=%+v after=%+v (CompareStale must never write)", before, after)
	}
}

// TestCompareStale_InPackageTestFile verifies that CompareStale compares the
// same files the indexer recorded, in-package _test.go files included: nothing
// is stale right after Build, and an edit to the test file is.
func TestCompareStale_InPackageTestFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/revaltest\n\ngo 1.23\n")
	writeFile(t, dir, "pkg/pkg.go", "package pkg\n\n// V returns 1.\nfunc V() int { return 1 }\n")
	writeFile(t, dir, "pkg/pkg_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 1 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")

	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)

	if _, err := Build(context.Background(), snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stale := stalePackages(t, snap, db, false); len(stale) != 0 {
		t.Errorf("CompareStale() = %v, want nothing stale for an untouched package with an in-package test file", stale)
	}

	writeFile(t, dir, "pkg/pkg_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 2 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")
	if stale, want := stalePackages(t, snap, db, false), "example.com/revaltest/pkg"; !slices.Contains(stale, want) {
		t.Errorf("CompareStale() = %v, want it to include %s after editing the in-package test file's content", stale, want)
	}
}

// TestCompareStale_NothingBuilt verifies that a database nothing was built in
// is stale as a whole.
func TestCompareStale_NothingBuilt(t *testing.T) {
	snap := loadTestSnapshot(t)
	db := openTestDB(t)
	ctx := context.Background()

	_, whole, _, err := CompareStale(ctx, snap, db, DefaultToolchainFingerprint(), "", false)
	if err != nil {
		t.Fatalf("CompareStale: %v", err)
	}
	if !whole {
		t.Error("CompareStale() wholeDBStale = false, want true for a database with nothing built yet")
	}
}

// TestCompareStale_ListsOnlyStalePackages verifies that CompareStale
// returns exactly the stale root packages' import paths, leaving both an
// unaffected sibling (leaf) and an unaffected dependent (top, which imports
// the corrupted package but not any of its changed fields) out of the
// result.
func TestCompareStale_ListsOnlyStalePackages(t *testing.T) {
	snap := loadTestSnapshot(t)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	old, err := db.GetUnit(ctx, store.Hash(pkgMid))
	if err != nil {
		t.Fatalf("GetUnit(mid): %v", err)
	}
	corrupted := old
	corrupted.ToolchainFingerprint = "corrupted-fingerprint"
	if err := db.PutUnitPointersBatch(map[uint64]store.UnitPointer{store.Hash(pkgMid): corrupted}); err != nil {
		t.Fatalf("PutUnitPointersBatch: %v", err)
	}

	pkgs := stalePackages(t, snap, db, false)
	if want := []string{pkgMid}; !reflect.DeepEqual(pkgs, want) {
		t.Errorf("CompareStale() pkgs = %v, want %v", pkgs, want)
	}
}

// TestPackageChanged covers an untouched package, one added since the Build,
// which has no recorded store.UnitPointer while the database as a whole is
// current, and a path the snapshot does not know, which is a caller's mistake
// rather than a change.
func TestPackageChanged(t *testing.T) {
	dir := mutableTestModule(t)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, loadSnapshot(t, dir), db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	writeFile(t, dir, "extra/extra.go", "package extra\n\n// V returns 1.\nfunc V() int { return 1 }\n")
	snap := loadSnapshot(t, dir)

	tests := []struct {
		path        string
		wantChanged bool
		wantErr     bool
	}{
		{path: pkgLeaf},
		{path: "example.com/idxmod/extra", wantChanged: true},
		{path: "example.com/idxmod/nonexistent", wantErr: true},
	}
	for _, tt := range tests {
		changed, err := PackageChanged(ctx, snap, db, tt.path, DefaultToolchainFingerprint(), "", false)
		if changed != tt.wantChanged || (err != nil) != tt.wantErr {
			t.Errorf("PackageChanged(%s) = %v, %v, want %v, error: %v", tt.path, changed, err, tt.wantChanged, tt.wantErr)
		}
	}
}

// TestRevalidateStale_FingerprintHalves pins the two independent halves
// DefaultToolchainFingerprint folds together (see its doc): the Go
// toolchain version and factsRebuildEpoch. A mismatch in either half alone
// must report wholeDBStale with no package listed, since either can mean the
// recorded facts no longer match what this binary would extract; matching on
// both halves must not, even though golance's own release version is no longer
// part of the fingerprint at all.
func TestRevalidateStale_FingerprintHalves(t *testing.T) {
	snap := loadTestSnapshot(t)
	ctx := context.Background()

	current := DefaultToolchainFingerprint()
	epochSuffix := "facts-epoch/" + strconv.Itoa(factsRebuildEpoch)
	otherGoVersion := "go1.99.0 " + epochSuffix
	otherEpoch := runtime.Version() + " facts-epoch/" + strconv.Itoa(factsRebuildEpoch+1)

	tests := []struct {
		name      string
		builtWith string
		wantStale bool
	}{
		{"same fingerprint on both sides", current, false},
		{"go-version-only mismatch", otherGoVersion, true},
		{"epoch-only mismatch", otherEpoch, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openTestDB(t)
			cas := openTestCAS(t)
			if _, err := Build(ctx, snap, db, cas, &Options{ToolchainFingerprint: tt.builtWith}); err != nil {
				t.Fatalf("Build: %v", err)
			}

			pkgs, wholeDBStale, _, err := CompareStale(ctx, snap, db, current, "", false)
			if err != nil {
				t.Fatalf("CompareStale: %v", err)
			}
			if wholeDBStale != tt.wantStale || len(pkgs) != 0 {
				t.Errorf("CompareStale() = %v, wholeDBStale %v, want no packages and %v (built with %q, compared under %q)", pkgs, wholeDBStale, tt.wantStale, tt.builtWith, current)
			}
		})
	}
}
