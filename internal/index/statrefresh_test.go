package index

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// builtModule returns a mutable module with its index built.
func builtModule(t *testing.T) (dir string, snap *graph.Snapshot, db *store.DB) {
	t.Helper()
	dir = mutableTestModule(t)
	snap = loadSnapshot(t, dir)
	db = openTestDB(t)
	if _, err := Build(context.Background(), snap, db, openTestCAS(t), &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	return dir, snap, db
}

// touchGoFiles changes the modification time of every Go file below dir and
// nothing else.
func touchGoFiles(t *testing.T, dir string) {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".go") {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	then := time.Now().Add(-time.Hour)
	for _, path := range files {
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatalf("touch: %v", err)
		}
	}
}

// watchHashReads calls after with each file a comparison reads to hash it, once
// its content has been read.
func watchHashReads(t *testing.T, after func(path string)) {
	t.Helper()
	read := hashReader
	hashReader = func(path string) ([]byte, error) {
		content, err := read(path)
		after(path)
		return content, err
	}
	t.Cleanup(func() { hashReader = read })
}

func compareStale(t *testing.T, snap *graph.Snapshot, db *store.DB) ([]string, *StatRefresh) {
	t.Helper()
	stale, whole, refresh, err := CompareStale(context.Background(), snap, db, DefaultToolchainFingerprint(), "", false)
	if err != nil || whole {
		t.Fatalf("CompareStale: whole database stale %v, err %v", whole, err)
	}
	return stale, refresh
}

func TestCompareStale_RecordsTheStatsOfTouchedFiles(t *testing.T) {
	dir, snap, db := builtModule(t)
	touchGoFiles(t, dir)
	var reads atomic.Int64
	watchHashReads(t, func(string) { reads.Add(1) })

	stale, refresh := compareStale(t, snap, db)
	if len(stale) != 0 || reads.Load() == 0 {
		t.Fatalf("first comparison: stale %v after %d reads, want none stale after reading the touched files", stale, reads.Load())
	}
	if n, err := refresh.Write(); err != nil || n == 0 {
		t.Fatalf("Write = %d, %v, want the touched units written", n, err)
	}

	reads.Store(0)
	stale, refresh = compareStale(t, snap, db)
	if len(stale) != 0 || reads.Load() != 0 {
		t.Errorf("second comparison: stale %v after %d reads, want none of either", stale, reads.Load())
	}
	if n, err := refresh.Write(); err != nil || n != 0 {
		t.Errorf("second Write = %d, %v, want nothing to write", n, err)
	}
}

func TestCompareStale_AFileChangedWhileHashedIsFoundNextTime(t *testing.T) {
	dir, snap, db := builtModule(t)
	touchGoFiles(t, dir)
	var once sync.Once
	watchHashReads(t, func(path string) {
		if !strings.HasSuffix(path, filepath.Join("leaf", "leaf.go")) {
			return
		}
		once.Do(func() {
			if err := os.WriteFile(path, []byte("package leaf\n\nfunc Changed() {}\n"), 0o600); err != nil {
				t.Errorf("edit leaf.go: %v", err)
			}
		})
	})

	stale, refresh := compareStale(t, snap, db)
	if len(stale) != 0 {
		t.Fatalf("stale = %v, want none: the content read was the recorded one", stale)
	}
	if _, err := refresh.Write(); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if stale, _ := compareStale(t, snap, db); !slices.Contains(stale, pkgLeaf) {
		t.Errorf("stale = %v, want %s among them", stale, pkgLeaf)
	}
}

func TestStatRefresh_LeavesAUnitWrittenSinceAlone(t *testing.T) {
	dir, snap, db := builtModule(t)
	touchGoFiles(t, dir)
	_, refresh := compareStale(t, snap, db)

	written, err := db.GetUnit(context.Background(), store.Hash(pkgLeaf))
	if err != nil {
		t.Fatalf("GetUnit: %v", err)
	}
	written.ExportHash++
	if err := db.PutUnitPointersBatch(map[uint64]store.UnitPointer{store.Hash(pkgLeaf): written}); err != nil {
		t.Fatalf("PutUnitPointersBatch: %v", err)
	}
	if _, err := refresh.Write(); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got, err := db.GetUnit(context.Background(), store.Hash(pkgLeaf))
	if err != nil {
		t.Fatalf("GetUnit: %v", err)
	}
	if !reflect.DeepEqual(got, written) {
		t.Errorf("pointer = %+v, want the one written since, %+v", got, written)
	}
}
