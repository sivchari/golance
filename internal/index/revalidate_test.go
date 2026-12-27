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

// TestCompareStale_NothingChanged verifies that a freshly built, untouched
// workspace reports no changes.
func TestCompareStale_NothingChanged(t *testing.T) {
	snap := loadTestSnapshot(t)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	if stale := stalePackages(t, snap, db, false); len(stale) != 0 {
		t.Errorf("CompareStale() = %v, want nothing stale for an untouched workspace", stale)
	}
}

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

// TestCompareStale_NothingChangedWithInPackageTestFile verifies that a
// package with an in-package _test.go file reports no changes right after
// Build: without folding test files into the same effective file set
// processUnit itself indexes, this would previously mismatch db's stored
// [store.UnitPointer].Files/ContentHash (which cover the test file) against
// pkg.GoFiles alone (which does not), reporting spurious churn on every
// call.
func TestCompareStale_NothingChangedWithInPackageTestFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/revaltest\n\ngo 1.23\n")
	writeFile(t, dir, "pkg/pkg.go", "package pkg\n\n// V returns 1.\nfunc V() int { return 1 }\n")
	writeFile(t, dir, "pkg/pkg_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 1 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")

	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	if stale := stalePackages(t, snap, db, false); len(stale) != 0 {
		t.Errorf("CompareStale() = %v, want nothing stale for an untouched package with an in-package test file", stale)
	}
}

// TestCompareStale_InPackageTestFileContentChangeDetected verifies that
// CompareStale detects a content change to an in-package _test.go file made
// outside of Build, the same way TestCompareStale_ContentChangeDetectedWithoutWriting
// verifies it for an ordinary file.
func TestCompareStale_InPackageTestFileContentChangeDetected(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/revaltest2\n\ngo 1.23\n")
	writeFile(t, dir, "pkg/pkg.go", "package pkg\n\n// V returns 1.\nfunc V() int { return 1 }\n")
	writeFile(t, dir, "pkg/pkg_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 1 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")

	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	testPath := filepath.Join(dir, "pkg", "pkg_test.go")
	edited := []byte("package pkg\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 2 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")
	if err := os.WriteFile(testPath, edited, 0o600); err != nil {
		t.Fatalf("edit pkg_test.go: %v", err)
	}

	if stale := stalePackages(t, snap, db, false); !slices.Contains(stale, "example.com/revaltest2/pkg") {
		t.Errorf("CompareStale() = %v, want it to include %s after editing the in-package test file's content", stale, "example.com/revaltest2/pkg")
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

// TestCompareStale_MismatchedFingerprintReportsWholeDBStale verifies that a
// database built under another toolchain is stale as a whole, with no package
// listed.
func TestCompareStale_MismatchedFingerprintReportsWholeDBStale(t *testing.T) {
	snap := loadTestSnapshot(t)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{ToolchainFingerprint: "go1.0-fake"}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	pkgs, wholeDBStale, _, err := CompareStale(ctx, snap, db, DefaultToolchainFingerprint(), "", false)
	if err != nil {
		t.Fatalf("CompareStale: %v", err)
	}
	if !wholeDBStale {
		t.Error("CompareStale() wholeDBStale = false, want true for a mismatched toolchain fingerprint")
	}
	if len(pkgs) != 0 {
		t.Errorf("CompareStale() pkgs = %v, want empty when wholeDBStale", pkgs)
	}
}

// TestPackageChanged_MissingUnitPointer verifies that PackageChanged reports
// true for a package snap knows about but db has never recorded a
// store.UnitPointer for, without that alone making the whole database look
// stale (db's build fingerprint still matches).
func TestPackageChanged_MissingUnitPointer(t *testing.T) {
	dir := mutableTestModule(t)
	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	writeFile(t, dir, "extra/extra.go", "package extra\n\n// V returns 1.\nfunc V() int { return 1 }\n")
	snap = loadSnapshot(t, dir)

	const pkgExtra = "example.com/idxmod/extra"
	changed, err := PackageChanged(ctx, snap, db, pkgExtra, DefaultToolchainFingerprint(), "", false)
	if err != nil {
		t.Fatalf("PackageChanged: %v", err)
	}
	if !changed {
		t.Error("PackageChanged() = false, want true for a package with no recorded UnitPointer")
	}
}

// TestPackageChanged_Unchanged verifies that PackageChanged reports false
// for a package right after Build, matching CompareStale's own
// TestRevalidate_NothingChanged.
func TestPackageChanged_Unchanged(t *testing.T) {
	snap := loadTestSnapshot(t)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	changed, err := PackageChanged(ctx, snap, db, pkgLeaf, DefaultToolchainFingerprint(), "", false)
	if err != nil {
		t.Fatalf("PackageChanged: %v", err)
	}
	if changed {
		t.Error("PackageChanged() = true, want false for an untouched package")
	}
}

// TestPackageChanged_UnknownPackage verifies that PackageChanged reports an
// error, not a boolean, for a path snap does not know about at all — a
// caller bug, not a "changed" condition.
func TestPackageChanged_UnknownPackage(t *testing.T) {
	snap := loadTestSnapshot(t)
	db := openTestDB(t)
	cas := openTestCAS(t)
	ctx := context.Background()

	if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	if _, err := PackageChanged(ctx, snap, db, "example.com/idxmod/nonexistent", DefaultToolchainFingerprint(), "", false); err == nil {
		t.Error("PackageChanged() error = nil, want an error for an unknown package path")
	}
}

// TestRevalidateStale_FingerprintHalves pins the two independent halves
// DefaultToolchainFingerprint folds together (see its doc): the Go
// toolchain version and factsRebuildEpoch. A mismatch in either half alone
// must report wholeDBStale, since either can mean the recorded facts no
// longer match what this binary would extract; matching on both halves
// must not, even though golance's own release version is no longer part of
// the fingerprint at all.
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

			_, wholeDBStale, _, err := CompareStale(ctx, snap, db, current, "", false)
			if err != nil {
				t.Fatalf("CompareStale: %v", err)
			}
			if wholeDBStale != tt.wantStale {
				t.Errorf("CompareStale() wholeDBStale = %v, want %v (built with %q, compared under %q)", wholeDBStale, tt.wantStale, tt.builtWith, current)
			}
		})
	}
}
