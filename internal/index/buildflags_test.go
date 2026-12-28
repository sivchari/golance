package index

import (
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

func TestBuild_BuildFlagsFingerprintDefaultsFromSnapshot(t *testing.T) {
	plain := loadTestSnapshot(t)
	tagged, err := graph.Load(graph.Options{Dir: plain.Dir(), BuildFlags: []string{"-tags=regressionh3"}}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if got := resolveBuildFlagsFingerprint(tagged, ""); got != tagged.BuildFlagsFingerprint() {
		t.Errorf("default fingerprint = %q, want %q", got, tagged.BuildFlagsFingerprint())
	}
	if got := resolveBuildFlagsFingerprint(tagged, "pinned"); got != "pinned" {
		t.Errorf("explicit fingerprint = %q, want pinned", got)
	}

	ctx := t.Context()
	build := func(snap *graph.Snapshot) (store.UnitPointer, store.UnitPointer) {
		t.Helper()
		db, cas := openTestDB(t), openTestCAS(t)
		if _, err := Build(ctx, snap, db, cas, &Options{}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		before, err := db.GetUnit(ctx, store.Hash(pkgLeaf))
		if err != nil {
			t.Fatalf("GetUnit after Build: %v", err)
		}
		if _, err := ReindexPackages(ctx, snap, db, cas, []string{pkgLeaf}, readFileDisk, &Options{}); err != nil {
			t.Fatalf("ReindexPackages: %v", err)
		}
		after, err := db.GetUnit(ctx, store.Hash(pkgLeaf))
		if err != nil {
			t.Fatalf("GetUnit after ReindexPackages: %v", err)
		}
		return before, after
	}

	a, reindexedA := build(plain)
	b, reindexedB := build(tagged)
	if a.ContentHash == b.ContentHash {
		t.Error("Build: ContentHash unchanged across build flags")
	}
	if a.BlobKey == b.BlobKey {
		t.Error("Build: BlobKey unchanged across build flags")
	}
	if reindexedA.ContentHash == reindexedB.ContentHash {
		t.Error("ReindexPackages: ContentHash unchanged across build flags")
	}
}
