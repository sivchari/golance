package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestOpen_CorruptFileSelfHeals verifies that Open discards and recreates a
// database file bbolt cannot parse at all (both meta pages invalid — see
// IsCorrupt). Unlike a lock held by another session, nothing about such a file
// (an external truncation, a write torn by a full disk, a bad restore) ever
// resolves on its own.
func TestOpen_CorruptFileSelfHeals(t *testing.T) {
	for name, corrupt := range map[string]func(path string) error{
		"truncated valid database": func(path string) error {
			db, err := Open(path)
			if err != nil {
				return err
			}
			err = db.PutUnit(&UnitEntry{PkgHash: 1, Pointer: UnitPointer{BlobKey: 42}})
			// Too short for any meta page.
			return errors.Join(err, db.Close(), os.Truncate(path, 100))
		},
		"never-a-database garbage bytes": func(path string) error {
			return os.WriteFile(path, []byte("not a bbolt database at all, just garbage 1234567890"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.db")
			if err := corrupt(path); err != nil {
				t.Fatalf("corrupt %s: %v", path, err)
			}
			db, err := Open(path)
			if err != nil {
				t.Fatalf("Open() on a corrupt file = %v, want it to discard and recreate it", err)
			}
			defer func() { _ = db.Close() }()

			if !db.WasRecreated() {
				t.Error("WasRecreated() = false, want true for a discarded corrupt file")
			}
			if _, err := db.GetUnit(context.Background(), 1); !errors.Is(err, ErrNotFound) {
				t.Errorf("GetUnit after recreate = %v, want ErrNotFound (old content must not resurrect)", err)
			}
			if err := db.PutUnit(&UnitEntry{PkgHash: 7, Pointer: UnitPointer{BlobKey: 99}}); err != nil {
				t.Errorf("PutUnit after recreate: %v", err)
			}
			if got, err := db.GetUnit(context.Background(), 7); err != nil || got.BlobKey != 99 {
				t.Errorf("GetUnit after recreate = %+v, %v, want BlobKey 99", got, err)
			}
		})
	}
}

// A Put interrupted between os.CreateTemp and os.Rename (a kill mid-write)
// leaves a file no key can be read from. GC reclaims it like any unreferenced
// blob, and like one spares it within GraceWindow, when the Put may still be
// running.
func TestCASGC_OrphanedPutTempFile(t *testing.T) {
	for name, tt := range map[string]struct {
		age   time.Duration
		swept int
	}{
		"past the grace window":   {GraceWindow + time.Hour, 1},
		"within the grace window": {0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cas, err := OpenCAS(dir)
			if err != nil {
				t.Fatalf("OpenCAS: %v", err)
			}
			// A real blob, so that the shard directory exists.
			if err := cas.Put(1, []byte("blob")); err != nil {
				t.Fatalf("Put: %v", err)
			}
			tmpPath := filepath.Join(dir, fmt.Sprintf("%016x", uint64(1))[:2], "tmp-crashed12345.blob")
			if err := os.WriteFile(tmpPath, []byte("partial write"), 0o600); err != nil {
				t.Fatalf("write temp file: %v", err)
			}
			modTime := time.Now().Add(-tt.age)
			if err := os.Chtimes(tmpPath, modTime, modTime); err != nil {
				t.Fatalf("Chtimes: %v", err)
			}

			stats, ran, err := cas.SweepIndex(time.Now(), true, func() (map[uint64]struct{}, bool) {
				return map[uint64]struct{}{1: {}}, true
			})
			if err != nil || !ran {
				t.Fatalf("SweepIndex ran = %v, error = %v", ran, err)
			}
			_, statErr := os.Stat(tmpPath)
			if gone := errors.Is(statErr, os.ErrNotExist); gone != (tt.swept == 1) || stats.SweptCount != tt.swept {
				t.Errorf("temp file stat = %v, SweptCount = %d, want %d swept", statErr, stats.SweptCount, tt.swept)
			}
			if !cas.Has(1) {
				t.Error("marked blob 1 was swept")
			}
		})
	}
}

// TestOpen_ConcurrentColdStartsAgainstSameNewPath simulates two golance
// sessions cold-starting an indexer build against the same not-yet-existing
// shared index database at once (see internal/server's buildIndexLocked
// doc): two real goroutines race Open against a brand new path with no
// synchronization beyond a start barrier. Exactly one must win outright;
// the other must either succeed once the winner closes (this test's own
// timing) or fail with IsLocked — never corrupt the file, never hang past
// openTimeout, and never panic under -race.
func TestOpen_ConcurrentColdStartsAgainstSameNewPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")

	const n = 8
	var start sync.WaitGroup
	start.Add(1)
	var wg sync.WaitGroup
	results := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start.Wait()
			db, err := Open(path)
			if err != nil {
				results <- err
				return
			}
			err = db.PutUnit(&UnitEntry{PkgHash: 1, Pointer: UnitPointer{BlobKey: 1}})
			results <- errors.Join(err, db.Close())
		}()
	}
	start.Done()
	wg.Wait()
	close(results)

	for err := range results {
		if err != nil && !IsLocked(err) {
			t.Errorf("concurrent cold-start Open/PutUnit/Close = %v, want nil or IsLocked", err)
		}
	}

	// The file must end up as a genuinely valid, openable database — not
	// corrupted by two writers racing bbolt's own file lock.
	final, err := Open(path)
	if err != nil {
		t.Fatalf("Open() after concurrent cold starts: %v", err)
	}
	defer func() { _ = final.Close() }()
	if _, err := final.GetUnit(context.Background(), 1); err != nil {
		t.Errorf("GetUnit after concurrent cold starts: %v", err)
	}
}
