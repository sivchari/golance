package store

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTestCAS(t *testing.T) *CAS {
	t.Helper()
	cas, err := OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("OpenCAS() error = %v", err)
	}
	return cas
}

func TestCASPutGetRoundTrip(t *testing.T) {
	cas := openTestCAS(t)
	const key = 12345

	if _, ok, err := cas.Get(context.Background(), key); err != nil || ok {
		t.Fatalf("Get() before Put = (%v, %v), want (false, nil)", ok, err)
	}
	if cas.Has(key) {
		t.Error("Has() before Put = true, want false")
	}

	want := []byte("unit-blob-contents")
	if err := cas.Put(key, want); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	got, ok, err := cas.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok {
		t.Fatal("Get() ok = false after Put, want true")
	}
	if !bytes.Equal(got, want) {
		t.Errorf("Get() = %q, want %q", got, want)
	}
	if !cas.Has(key) {
		t.Error("Has() after Put = false, want true")
	}
}

// TestCASConcurrentPutSameKeySameContent verifies that many goroutines (a
// stand-in for many processes/worktrees) racing to Put the same key with
// identical content — the only case that can happen, since the key is a
// deterministic function of the content — never corrupts the stored blob
// and never errors.
func TestCASConcurrentPutSameKeySameContent(t *testing.T) {
	cas := openTestCAS(t)
	const key = 42
	content := make([]byte, 64*1024)
	for i := range content {
		content[i] = byte(i)
	}

	const n = 32
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = cas.Put(key, content)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: Put() error = %v", i, err)
		}
	}

	got, ok, err := cas.Get(context.Background(), key)
	if err != nil || !ok {
		t.Fatalf("Get() after concurrent Put = (%v, %v, %v), want (data, true, nil)", got, ok, err)
	}
	if !bytes.Equal(got, content) {
		t.Error("Get() after concurrent Put returned corrupted content")
	}

	// No leftover temp files: every writer's temp file was either renamed
	// into place or cleaned up.
	shardDir := filepath.Dir(cas.blobPath(key))
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", shardDir, err)
	}
	if len(entries) != 1 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("shard directory has %d entries, want 1 (no leftover temp files): %v", len(entries), names)
	}
}

func TestCASPut_RecreatesRemovedShard(t *testing.T) {
	cas := openTestCAS(t)
	const first, next = 42, 43 // Both keys use the same shard.
	if err := cas.Put(first, []byte("old")); err != nil {
		t.Fatal(err)
	}
	path := cas.blobPath(first)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}

	want := []byte("new")
	if err := cas.Put(next, want); err != nil {
		t.Fatalf("Put() after shard removal: %v", err)
	}
	got, ok, err := cas.Get(t.Context(), next)
	if err != nil || !ok || !bytes.Equal(got, want) {
		t.Fatalf("Get() = (%q, %t, %v), want (%q, true, nil)", got, ok, err, want)
	}
}

// A blob is replaced as a whole, never written over: whoever has it open, and
// a write cut short, keeps all of the one that was there.
func TestCASPut_ReplacesABlobAsAWhole(t *testing.T) {
	cas := openTestCAS(t)
	const key = 7
	first := []byte("the first and longer blob")
	if err := cas.Put(key, first); err != nil {
		t.Fatalf("Put: %v", err)
	}
	open, err := os.Open(cas.blobPath(key))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := open.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	if err := cas.Put(key, []byte("the second")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got, err := io.ReadAll(open); err != nil || !bytes.Equal(got, first) {
		t.Errorf("the blob that was open = %q, %v, want %q", got, err, first)
	}
}

// TestCASGCSweepsUnreferencedKeepsMarkedAndYoung verifies GC's core
// mark-and-sweep property in one pass: a marked-but-old blob and an
// unmarked-but-young blob both survive, while an unmarked, old blob is
// swept, and the counts and sizes it logs say so.
func TestCASGCSweepsUnreferencedKeepsMarkedAndYoung(t *testing.T) {
	cas := openTestCAS(t)
	for key, content := range map[uint64]string{
		1: "referenced-old",
		2: "unreferenced-old",
		3: "unreferenced-young",
	} {
		if err := cas.Put(key, []byte(content)); err != nil {
			t.Fatalf("Put(%d): %v", key, err)
		}
	}
	old := time.Now().Add(-GraceWindow - time.Hour)
	for _, key := range []uint64{1, 2} {
		if err := os.Chtimes(cas.blobPath(key), old, old); err != nil {
			t.Fatalf("Chtimes(%d): %v", key, err)
		}
	}
	// key 3 keeps its just-written (young) mtime.

	marks := map[uint64]struct{}{1: {}}
	stats, ran, err := cas.SweepIndex(time.Now(), true, func() (map[uint64]struct{}, bool) {
		return marks, true
	})
	if err != nil || !ran {
		t.Fatalf("SweepIndex() ran = %v, error = %v", ran, err)
	}
	stats.Duration = 0
	want := GCStats{
		SweptCount: 1, SweptBytes: int64(len("unreferenced-old")),
		KeptCount: 2, KeptBytes: int64(len("referenced-old") + len("unreferenced-young")),
	}
	if stats != want {
		t.Errorf("SweepIndex() = %+v, want %+v", stats, want)
	}
	for key, kept := range map[uint64]bool{1: true, 2: false, 3: true} {
		if cas.Has(key) != kept {
			t.Errorf("Has(%d) = %v after GC, want %v", key, !kept, kept)
		}
	}
}

// TestCASGCAgedIgnoresMarksSweepsByAgeAlone verifies GCAged's contract for
// a CAS directory with no mark set at all (internal/depexport's
// machine-global cache, which no per-repo index database ever references):
// a blob older than maxAge is swept regardless of any marks map passed in,
// and a young one survives — marks is accepted only so GCAged can share
// sweep's implementation with GC, never actually consulted meaningfully
// here.
func TestCASGCAgedIgnoresMarksSweepsByAgeAlone(t *testing.T) {
	cas := openTestCAS(t)
	const maxAge = 30 * 24 * time.Hour
	for key, content := range map[uint64]string{
		1: "old",
		2: "young",
	} {
		if err := cas.Put(key, []byte(content)); err != nil {
			t.Fatalf("Put(%d): %v", key, err)
		}
	}
	old := time.Now().Add(-maxAge - time.Hour)
	if err := os.Chtimes(cas.blobPath(1), old, old); err != nil {
		t.Fatalf("Chtimes(1): %v", err)
	}

	stats, err := cas.GCAged(time.Now(), maxAge)
	if err != nil {
		t.Fatalf("GCAged() error = %v", err)
	}
	if stats.SweptCount != 1 {
		t.Errorf("GCAged() SweptCount = %d, want 1", stats.SweptCount)
	}
	if stats.KeptCount != 1 {
		t.Errorf("GCAged() KeptCount = %d, want 1", stats.KeptCount)
	}
	if cas.Has(1) {
		t.Error("Has(1) = true after GCAged, want false (older than maxAge)")
	}
	if !cas.Has(2) {
		t.Error("Has(2) = false after GCAged, want true (younger than maxAge)")
	}
}

// Both rate-limited passes sweep on their first call and do not walk the
// directory again until their interval has passed.
func TestCASMaybeGCRespectsInterval(t *testing.T) {
	const maxAge = 30 * 24 * time.Hour
	for name, tt := range map[string]struct {
		age time.Duration
		gc  func(*CAS) (GCStats, bool, error)
	}{
		"SweepIndex": {GraceWindow + time.Hour, func(c *CAS) (GCStats, bool, error) {
			return c.SweepIndex(time.Now(), false, func() (map[uint64]struct{}, bool) {
				return nil, true
			})
		}},
		"MaybeGCAged": {maxAge + time.Hour, func(c *CAS) (GCStats, bool, error) {
			return c.MaybeGCAged(time.Now(), maxAge, 7*24*time.Hour)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cas := openTestCAS(t)
			for _, sweeps := range []bool{true, false} {
				if err := cas.Put(1, []byte("old")); err != nil {
					t.Fatalf("Put: %v", err)
				}
				old := time.Now().Add(-tt.age)
				if err := os.Chtimes(cas.blobPath(1), old, old); err != nil {
					t.Fatalf("Chtimes: %v", err)
				}
				stats, ran, err := tt.gc(cas)
				if err != nil {
					t.Fatalf("gc: %v", err)
				}
				if ran != sweeps || cas.Has(1) == sweeps || (sweeps && stats.SweptCount != 1) {
					t.Errorf("ran = %v, blob kept = %v, SweptCount = %d, want a sweep: %v", ran, cas.Has(1), stats.SweptCount, sweeps)
				}
			}
		})
	}
}

// A writer can finish while the mark set is being collected. Its adoption
// of an old blob must invalidate that set even after it releases its lock.
func TestSweepIndex_WriterDuringCollection(t *testing.T) {
	cas := openTestCAS(t)
	writer, err := OpenCAS(cas.Dir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-GraceWindow - time.Hour)
	for _, key := range []uint64{1, 2} {
		if err := cas.Put(key, []byte("old")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(cas.blobPath(key), old, old); err != nil {
			t.Fatal(err)
		}
	}
	_, ran, err := cas.SweepIndex(now, false, func() (map[uint64]struct{}, bool) {
		release, err := writer.BeginIndexWrite(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		return nil, true
	})
	if err != nil || ran || !cas.Has(1) || !cas.Has(2) {
		t.Fatalf("interrupted sweep: ran=%t kept=(%t, %t) err=%v", ran, cas.Has(1), cas.Has(2), err)
	}

	// An interrupted pass must not throttle the retry.
	_, ran, err = cas.SweepIndex(now, false, func() (map[uint64]struct{}, bool) {
		return map[uint64]struct{}{1: {}}, true
	})
	if err != nil || !ran || !cas.Has(1) || cas.Has(2) {
		t.Fatalf("retry: ran=%t kept=(%t, %t) err=%v", ran, cas.Has(1), cas.Has(2), err)
	}
}

// TestCASMembers_SkipsUnfinishedMarker covers a process that ended while
// writing its marker.
func TestCASMembers_SkipsUnfinishedMarker(t *testing.T) {
	dir := t.TempDir()
	if err := recordCASMember(dir, "/some/index.db"); err != nil {
		t.Fatalf("recordCASMember: %v", err)
	}
	unfinished := filepath.Join(dir, membersDirName, memberTempPrefix+"123")
	if err := os.WriteFile(unfinished, []byte("/some/ot"), 0o600); err != nil {
		t.Fatalf("write %s: %v", unfinished, err)
	}
	got, err := CASMembers(dir)
	if err != nil {
		t.Fatalf("CASMembers: %v", err)
	}
	if len(got) != 1 || got[0] != "/some/index.db" {
		t.Errorf("CASMembers = %q, want [/some/index.db]", got)
	}
}
