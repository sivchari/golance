package index

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// A replaced module changed during a Build must not leave results made from
// one content recorded under the key of another, whether its export data is
// persisted or not.
func TestBuild_AReplacedDependencyChangedWhileCheckedAgainst(t *testing.T) {
	for _, persisted := range []bool{false, true} {
		t.Run(fmt.Sprintf("export data persisted %v", persisted), func(t *testing.T) {
			dir := replacedModule(t)
			snap := loadSnapshot(t, dir)
			db := openTestDB(t)
			opts := &Options{}
			if persisted {
				opts.DepCAS = openTestCAS(t)
			}
			// T, which use refers to, is gone from the disk after the first read.
			rewriteAfterRead(t, "dep/dep.go", 1, "package dep\n")

			stats, err := Build(context.Background(), snap, db, openTestCAS(t), opts)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}

			if stats.Errors != 0 || stats.Incomplete != 0 {
				t.Errorf("Build: %d errors, %d incomplete, want none: checked against what was hashed", stats.Errors, stats.Incomplete)
			}
			if stale := stalePackages(t, loadSnapshot(t, dir), db, false); !slices.Equal(stale, []string{pkgReplacedUse}) {
				t.Errorf("stale after the change = %v, want [%s]", stale, pkgReplacedUse)
			}
		})
	}
}
