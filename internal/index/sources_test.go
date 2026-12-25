package index

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// changeAfterRead rewrites the file at suffix, once, when it has been read for
// the nth time: what was read is returned, what is on disk differs.
func changeAfterRead(t *testing.T, suffix string, nth int) {
	t.Helper()
	rewriteAfterRead(t, suffix, nth, "package leaf\n\nfunc Changed() {}\n")
}

// rewriteAfterRead is changeAfterRead with the content the file is given.
func rewriteAfterRead(t *testing.T, suffix string, nth int, changed string) {
	t.Helper()
	read := diskRead
	var reads atomic.Int64
	diskRead = func(path string) ([]byte, error) {
		content, err := read(path)
		if !strings.HasSuffix(path, suffix) {
			return content, err
		}
		if reads.Add(1) != int64(nth) {
			return content, err
		}
		if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
			t.Errorf("change %s: %v", path, err)
		}
		// Long enough ago to be taken as proof, were it recorded.
		then := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Errorf("Chtimes %s: %v", path, err)
		}
		return content, err
	}
	t.Cleanup(func() { diskRead = read })
}

// buildThenTouch builds snap, the module in dir, and then changes the
// modification time of leaf.go and nothing else.
func buildThenTouch(t *testing.T, dir string, snap *graph.Snapshot, db *store.DB, cas *store.CAS) {
	t.Helper()
	if _, err := Build(context.Background(), snap, db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	then := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, "leaf", "leaf.go"), then, then); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
}

// checkLeafNotTakenForCurrent fails t unless leaf is found stale or its unit
// records what is on disk.
func checkLeafNotTakenForCurrent(t *testing.T, snap *graph.Snapshot, db *store.DB) {
	t.Helper()
	stale, _ := compareStale(t, snap, db)
	if slices.Contains(stale, pkgLeaf) {
		return
	}

	unit, err := db.GetUnit(context.Background(), store.Hash(pkgLeaf))
	if err != nil {
		t.Fatalf("GetUnit: %v", err)
	}
	leaf, ok := snap.Package(pkgLeaf)
	if !ok {
		t.Fatalf("no package %s", pkgLeaf)
	}
	fp := snap.WithToolchain(resolveBuildFlagsFingerprint(snap, ""))
	onDisk, err := contentHash(leaf.GoFiles, fp, os.ReadFile, snap.Dir(), false)
	if err != nil {
		t.Fatalf("contentHash: %v", err)
	}
	if unit.ContentHash != onDisk {
		t.Error("the unit is taken for current but records other content than is on disk")
	}
}

// A file changed while it is being indexed must not end up recorded as current
// under what was read of it before.
func TestBuild_AFileChangedWhileIndexedIsNotTakenForCurrent(t *testing.T) {
	for _, again := range []bool{false, true} {
		for nth := 1; nth <= 3; nth++ {
			t.Run(fmt.Sprintf("touched files built again %v, changed after read %d", again, nth), func(t *testing.T) {
				dir := mutableTestModule(t)
				snap := loadSnapshot(t, dir)
				db, cas := openTestDB(t), openTestCAS(t)
				touchGoFiles(t, dir)
				if again {
					buildThenTouch(t, dir, snap, db, cas)
				}

				changeAfterRead(t, filepath.Join("leaf", "leaf.go"), nth)
				if _, err := Build(context.Background(), snap, db, cas, &Options{}); err != nil {
					t.Fatalf("Build: %v", err)
				}
				checkLeafNotTakenForCurrent(t, snap, db)
			})
		}
	}
}

// A file written again within the granularity of its modification time keeps
// size and time, so those of a file just written prove nothing.
func TestCompareStale_AFileJustWrittenIsReadAgain(t *testing.T) {
	dir := mutableTestModule(t)
	snap := loadSnapshot(t, dir)
	db := openTestDB(t)
	path := filepath.Join(dir, "leaf", "leaf.go")
	// A time ahead counts as just written however slow the build is.
	ahead := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, ahead, ahead); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	if _, err := Build(context.Background(), snap, db, openTestCAS(t), &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("X"), int(info.Size())), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	if stale, _ := compareStale(t, snap, db); !slices.Contains(stale, pkgLeaf) {
		t.Errorf("stale = %v, want %s among them", stale, pkgLeaf)
	}
}
