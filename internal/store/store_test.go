package store

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return db
}

func TestDBUnitPointerRoundTrip(t *testing.T) {
	db := openTestDB(t)
	const pkgHash = 12345

	if _, err := db.GetUnit(context.Background(), pkgHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUnit before Put: err = %v, want ErrNotFound", err)
	}

	want := UnitPointer{
		BlobKey:     7,
		ContentHash: 9,
		Files: []FileStat{
			{Path: "/a.go", Size: 10, ModTimeNanos: 1234},
			{Path: "/b.go", Size: 0, ModTimeNanos: 5678},
		},
	}
	if err := db.PutUnit(&UnitEntry{PkgHash: pkgHash, Pointer: want}); err != nil {
		t.Fatalf("PutUnit() error = %v", err)
	}

	got, err := db.GetUnit(context.Background(), pkgHash)
	if err != nil {
		t.Fatalf("GetUnit() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GetUnit() = %+v, want %+v", got, want)
	}
}

func TestDBPutUnitAppliesIndexEntries(t *testing.T) {
	db := openTestDB(t)
	entry := UnitEntry{
		PkgHash: 1,
		Pointer: UnitPointer{BlobKey: 7, ContentHash: 9},
		Index: PackageIndexEntries{
			Names:   []NameEntry{{Name: "Foo", IDHash: 100}},
			Methods: []MethodSymbolEntry{{Name: "String", Entry: MethodEntry{PkgHash: 1, TypeSymbolIDHash: 100}}},
			SymStrs: []SymStrEntry{{IDHash: 100, SymbolID: "pkg#Foo"}},
		},
	}
	if err := db.PutUnit(&entry); err != nil {
		t.Fatalf("PutUnit() error = %v", err)
	}

	names, err := db.LookupNamePrefix(context.Background(), "foo")
	if err != nil || len(names["foo"]) != 1 || names["foo"][0] != 100 {
		t.Errorf("LookupNamePrefix(foo) = %v, %v, want [100], nil", names, err)
	}
	methods, err := db.LookupMethod(context.Background(), "String")
	if err != nil || len(methods) != 1 {
		t.Errorf("LookupMethod(String) = %v, %v, want 1 entry", methods, err)
	}
	strs, err := db.SymbolIDStrings(context.Background(), 100)
	if err != nil || len(strs) != 1 || strs[0] != "pkg#Foo" {
		t.Errorf("SymbolIDStrings(100) = %v, %v, want [pkg#Foo]", strs, err)
	}
}

func TestDBPutUnitPointersBatchLeavesIndexUntouched(t *testing.T) {
	db := openTestDB(t)
	if err := db.PutUnit(&UnitEntry{
		PkgHash: 1,
		Pointer: UnitPointer{BlobKey: 10, ContentHash: 1},
		Index: PackageIndexEntries{
			Names:    []NameEntry{{Name: "Foo", IDHash: 100}},
			Postings: []PostingEntry{{TargetPkgHash: 100, TargetIDHash: 200, File: "a.go", Line: 1, Col: 1, EndCol: 2}},
		},
	}); err != nil {
		t.Fatalf("PutUnit() error = %v", err)
	}

	refreshed := UnitPointer{BlobKey: 10, ContentHash: 1, Files: []FileStat{{Path: "/a.go", Size: 1, ModTimeNanos: 2}}}
	if err := db.PutUnitPointersBatch(map[uint64]UnitPointer{1: refreshed}); err != nil {
		t.Fatalf("PutUnitPointersBatch() error = %v", err)
	}

	got, err := db.GetUnit(context.Background(), 1)
	if err != nil || !reflect.DeepEqual(got, refreshed) {
		t.Errorf("GetUnit() after PutUnitPointersBatch = %+v, %v, want %+v", got, err, refreshed)
	}
	names, err := db.LookupNamePrefix(context.Background(), "foo")
	if err != nil || len(names["foo"]) != 1 {
		t.Errorf("LookupNamePrefix(foo) after PutUnitPointersBatch = %v, %v, want the original index entry untouched", names, err)
	}
	recs, err := db.PostingsFor(context.Background(), 100, 200)
	if err != nil || len(recs) != 1 {
		t.Errorf("PostingsFor() after PutUnitPointersBatch = %+v, %v, want the original posting untouched", recs, err)
	}
}

func TestDBNameIndexPrefixScan(t *testing.T) {
	db := openTestDB(t)
	names := []NameEntry{{Name: "Foo", IDHash: 1}, {Name: "Foo", IDHash: 2}, {Name: "FooBar", IDHash: 3}, {Name: "Baz", IDHash: 4}}
	if err := db.PutUnitsBatch([]UnitEntry{{PkgHash: 1, Index: PackageIndexEntries{Names: names}}}); err != nil {
		t.Fatalf("PutUnitsBatch() error = %v", err)
	}

	got, err := db.LookupNamePrefix(context.Background(), "foo")
	if err != nil {
		t.Fatalf("LookupNamePrefix(foo) error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("LookupNamePrefix(foo) returned %d names, want 2: %v", len(got), got)
	}
	if ids := got["foo"]; len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Errorf("LookupNamePrefix(foo)[\"foo\"] = %v, want [1 2]", ids)
	}
	if ids := got["foobar"]; len(ids) != 1 || ids[0] != 3 {
		t.Errorf("LookupNamePrefix(foo)[\"foobar\"] = %v, want [3]", ids)
	}
	if _, ok := got["baz"]; ok {
		t.Errorf("LookupNamePrefix(foo) unexpectedly contains baz")
	}
}

// TestPutUnitsBatch_IndexEntriesDedupeAcrossPackages covers the shape the
// per-entry key layout exists for: many packages contributing the same
// name, methods, and SymbolID string in one batch must each appear exactly
// once, with every field of a method entry intact.
func TestPutUnitsBatch_IndexEntriesDedupeAcrossPackages(t *testing.T) {
	db := openTestDB(t)
	method := MethodEntry{PkgHash: 1, TypeSymbolIDHash: 2, MethodPkgHash: 3, MethodIDHash: 4, Fingerprint: 5}
	other := MethodEntry{PkgHash: 2, TypeSymbolIDHash: 20}
	var entries []UnitEntry
	for i := range uint64(50) {
		entries = append(entries, UnitEntry{
			PkgHash: i + 1,
			Index: PackageIndexEntries{
				Names:   []NameEntry{{Name: "New", IDHash: i%10 + 1}, {Name: "NewThing", IDHash: 99}},
				Methods: []MethodSymbolEntry{{Name: "String", Entry: method}, {Name: "String", Entry: other}},
				SymStrs: []SymStrEntry{{IDHash: 7, SymbolID: "p#New"}, {IDHash: 7, SymbolID: "q#New"}},
			},
		})
	}
	if err := db.PutUnitsBatch(entries); err != nil {
		t.Fatalf("PutUnitsBatch() error = %v", err)
	}

	names, err := db.LookupNamePrefix(context.Background(), "new")
	if err != nil {
		t.Fatalf("LookupNamePrefix(new) error = %v", err)
	}
	if want := []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !slices.Equal(names["new"], want) {
		t.Errorf("LookupNamePrefix(new)[new] = %v, want %v", names["new"], want)
	}
	if want := []uint64{99}; !slices.Equal(names["newthing"], want) {
		t.Errorf("LookupNamePrefix(new)[newthing] = %v, want %v", names["newthing"], want)
	}

	methods, err := db.LookupMethod(context.Background(), "String")
	slices.SortFunc(methods, func(a, b MethodEntry) int { return cmp.Compare(a.PkgHash, b.PkgHash) })
	if want := []MethodEntry{method, other}; err != nil || !slices.Equal(methods, want) {
		t.Errorf("LookupMethod(String) = %v, %v, want %v", methods, err, want)
	}
	if methods, err := db.LookupMethod(context.Background(), "Str"); err != nil || methods != nil {
		t.Errorf("LookupMethod(Str) = %v, %v, want nil, nil (a method-name prefix must not match)", methods, err)
	}

	strs, err := db.SymbolIDStrings(context.Background(), 7)
	if want := []string{"p#New", "q#New"}; err != nil || !slices.Equal(strs, want) {
		t.Errorf("SymbolIDStrings(7) = %v, %v, want %v", strs, err, want)
	}
	if strs, err := db.SymbolIDStrings(context.Background(), 8); err != nil || strs != nil {
		t.Errorf("SymbolIDStrings(8) = %v, %v, want nil, nil", strs, err)
	}
}

// Hashes and symbol IDs are persisted, so their exact forms are pinned rather
// than two calls of one process compared.
func TestPersistedIdentifiers(t *testing.T) {
	if got := Hash("foo"); got != 0xdcb27518fed9d577 {
		t.Errorf("Hash(\"foo\") = %#x, want %#x (FNV-1a)", got, uint64(0xdcb27518fed9d577))
	}
	if got, want := BuildSymbolID("example.com/pkg", "Foo"), "example.com/pkg#Foo"; got != want {
		t.Errorf("BuildSymbolID() = %q, want %q", got, want)
	}
}

// editMeta changes the meta bucket of the closed database at path, as another
// build of golance would have left it.
func editMeta(t *testing.T, path string, edit func(meta *bbolt.Bucket) error) {
	t.Helper()
	bdb, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	err = bdb.Update(func(tx *bbolt.Tx) error { return edit(tx.Bucket(bucketMeta)) })
	if err := errors.Join(err, bdb.Close()); err != nil {
		t.Fatalf("edit meta bucket: %v", err)
	}
}

func olderSchema(meta *bbolt.Bucket) error {
	return meta.Put(schemaVersionKey, binary.LittleEndian.AppendUint16(nil, schemaVersion-1))
}

// TestOpen_DiscardsDatabaseOfAnotherSchema covers a database whose records
// would otherwise be served: one written before the version was recorded still
// decodes, with BlobKeys that no CAS resolves, and one of an older version has
// buckets in a layout that misdecodes rather than errs.
func TestOpen_DiscardsDatabaseOfAnotherSchema(t *testing.T) {
	for name, edit := range map[string]func(*bbolt.Bucket) error{
		"no version":    func(meta *bbolt.Bucket) error { return meta.Delete(schemaVersionKey) },
		"older version": olderSchema,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.db")
			db, err := Open(path)
			if err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			err = db.PutUnit(&UnitEntry{PkgHash: 1, Pointer: UnitPointer{BlobKey: 7, ContentHash: 9}})
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatalf("seed: %v", err)
			}
			editMeta(t, path, edit)

			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("Open() of the edited database error = %v", err)
			}
			t.Cleanup(func() {
				if err := reopened.Close(); err != nil {
					t.Errorf("Close() error = %v", err)
				}
			})
			if _, err := reopened.GetUnit(context.Background(), 1); !errors.Is(err, ErrNotFound) {
				t.Errorf("GetUnit(1) = %v, want ErrNotFound", err)
			}
			if !reopened.WasRecreated() {
				t.Error("WasRecreated() = false after Open discarded the database, want true")
			}
		})
	}
}

// Without Options.Timeout, bbolt.Open retries its exclusive flock forever,
// which hung the initialize request of a second editor window. Nor may the
// locked file be taken for a corrupt one and replaced.
func TestOpen_SecondOpenOnLockedDatabaseReturnsAnErrorInsteadOfHanging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")

	held, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := held.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	start := time.Now()
	_, err = Open(path)
	elapsed := time.Since(start)

	if !errors.Is(err, bolterrors.ErrTimeout) {
		t.Fatalf("second Open() on a locked database error = %v, want an error wrapping bolterrors.ErrTimeout", err)
	}
	if elapsed >= openTimeout+2*time.Second {
		t.Fatalf("second Open() took %s to fail, want it to fail at around openTimeout (%s) instead of hanging", elapsed, openTimeout)
	}
	if !IsLocked(err) {
		t.Errorf("IsLocked(%v) = false, want true", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("locked database file removed by a second Open: %v", err)
	}
}

// TestIsLocked_OrdinaryErrorIsNotLocked verifies IsLocked does not treat an
// unrelated open failure (here, a missing parent directory) as a lock
// timeout — internal/server's fallback logic must only trigger on genuine
// contention, not any open error.
func TestIsLocked_OrdinaryErrorIsNotLocked(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "missing-dir", "index.db"))
	if err == nil {
		t.Fatal("Open() into a missing parent directory succeeded, want an error")
	}
	if IsLocked(err) {
		t.Errorf("IsLocked(%v) = true, want false for a non-lock open failure", err)
	}
}

// TestTryClaimAbandoned_UnlockedFileIsRemoved verifies that a database file
// nothing currently holds open (the orphan left behind by a session that
// exited without cleaning up after itself — see internal/server's
// cleanupOrphanedPrivateIndexes) is claimed and removed.
func TestTryClaimAbandoned_UnlockedFileIsRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orphan.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if !TryClaimAbandoned(path) {
		t.Fatal("TryClaimAbandoned() on an unlocked file = false, want true")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("os.Stat(%s) after TryClaimAbandoned = %v, want IsNotExist", path, err)
	}
}

// TestTryClaimAbandoned_LockedFileIsLeftAlone verifies that a database file
// still genuinely held open by a live process is left untouched — the
// counterpart property to TestTryClaimAbandoned_UnlockedFileIsRemoved,
// guarding against a cleanup pass ever deleting a private index another
// session is still actively using.
func TestTryClaimAbandoned_LockedFileIsLeftAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "in-use.db")
	held, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := held.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	if TryClaimAbandoned(path) {
		t.Fatal("TryClaimAbandoned() on a locked file = true, want false")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("os.Stat(%s) after TryClaimAbandoned on a locked file = %v, want it to still exist", path, err)
	}
}

// TestTryClaimAbandoned_MissingFile verifies TryClaimAbandoned reports
// false without creating path, for a file that no longer exists (e.g.
// already removed by a racing cleanup pass in another session).
func TestTryClaimAbandoned_MissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "never-existed.db")
	if TryClaimAbandoned(path) {
		t.Fatal("TryClaimAbandoned() on a nonexistent file = true, want false")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("TryClaimAbandoned() created %s, want it to remain absent", path)
	}
}

// TestOpen_DiscardStaleHoldsLockThroughout verifies that discarding a
// schema-stale database happens without ever releasing path's OS-level
// exclusive lock: while resetStale's write transaction is in flight, a
// concurrent attempt to open the same path must block on that lock rather
// than succeed, which the old Close/Remove/reopen sequence this replaced
// could not guarantee — a second process racing the identical discard
// decision could open the freshly-removed, not-yet-recreated path in that
// old window and lose whatever it had already started writing (see L2 in
// audit-silent-failures.md).
func TestOpen_DiscardStaleHoldsLockThroughout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	editMeta(t, path, olderSchema)

	probed := make(chan struct{})
	prev := testResetStaleHook
	testResetStaleHook = func() {
		defer close(probed)
		_, err := OpenReadOnlyTimeout(path, 50*time.Millisecond)
		if err == nil {
			t.Error("concurrent Open during discard-and-recreate succeeded, want the exclusive lock still held")
			return
		}
		if !IsLocked(err) {
			t.Errorf("concurrent Open during discard-and-recreate error = %v, want a lock timeout", err)
		}
	}
	t.Cleanup(func() { testResetStaleHook = prev })

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() on a stale database error = %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	select {
	case <-probed:
	default:
		t.Fatal("testResetStaleHook never ran; Open did not take the discardStale path")
	}
	if !reopened.WasRecreated() {
		t.Error("WasRecreated() = false after Open discarded a stale schema, want true")
	}
}

// Only an Open that discards a database reports WasRecreated, which Compact
// keys off: neither a new file nor an ordinary reopen does.
func TestWasRecreated_NothingDiscardedIsFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	for _, open := range []string{"new file", "reopen"} {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("Open() of a %s error = %v", open, err)
		}
		if db.WasRecreated() {
			t.Errorf("WasRecreated() = true for a %s, want false", open)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}
}

// TestPutCASDirRoundTrip verifies CASDir returns what PutCASDir recorded, and
// that the database is also listed as a member of the directory, which the CAS
// GC reads without opening it.
func TestPutCASDirRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.CASDir(); !errors.Is(err, ErrNotFound) {
		t.Errorf("CASDir() before PutCASDir = %v, want ErrNotFound", err)
	}

	dir := t.TempDir()
	if err := db.PutCASDir(dir); err != nil {
		t.Fatalf("PutCASDir() error = %v", err)
	}
	if got, err := db.CASDir(); err != nil || got != dir {
		t.Errorf("CASDir() = %q, %v, want %q", got, err, dir)
	}
	if members, err := CASMembers(dir); err != nil || !slices.Equal(members, []string{dbPath}) {
		t.Errorf("CASMembers(%q) = %v, %v, want [%q]", dir, members, err, dbPath)
	}
}

// TestCollectBlobKeys verifies CollectBlobKeys adds every stored
// UnitPointer.BlobKey into the caller's marks set, merging into whatever
// was already there (the union property internal/server's CAS GC relies on
// when combining marks from multiple index databases).
func TestCollectBlobKeys(t *testing.T) {
	db := openTestDB(t)
	entries := []UnitEntry{
		{PkgHash: 1, Pointer: UnitPointer{BlobKey: 101}},
		{PkgHash: 2, Pointer: UnitPointer{BlobKey: 102}},
	}
	if err := db.PutUnitsBatch(entries); err != nil {
		t.Fatalf("PutUnitsBatch() error = %v", err)
	}

	marks := map[uint64]struct{}{999: {}} // pre-existing entry from another database
	skipped, err := db.CollectBlobKeys(marks)
	if err != nil {
		t.Fatalf("CollectBlobKeys() error = %v", err)
	}
	if skipped != 0 {
		t.Errorf("CollectBlobKeys() skipped = %d, want 0 (every record here decodes cleanly)", skipped)
	}

	want := map[uint64]struct{}{999: {}, 101: {}, 102: {}}
	if len(marks) != len(want) {
		t.Fatalf("CollectBlobKeys() marks = %v, want %v", marks, want)
	}
	for k := range want {
		if _, ok := marks[k]; !ok {
			t.Errorf("CollectBlobKeys() marks missing key %d", k)
		}
	}
}

// TestCollectBlobKeys_SkipsUndecodableRecord verifies that a "unit" bucket
// record CollectBlobKeys cannot decode (a corrupt or foreign-schema entry)
// is both skipped (its BlobKey never reaches marks, since there is no
// reliable way to read it) and counted in skipped — the signal
// internal/server's RunCASGC relies on to tell "read every record" apart
// from "read every record that happened to decode" before trusting the
// resulting mark set enough to sweep against it (see M7 in
// audit-silent-failures.md).
func TestCollectBlobKeys_SkipsUndecodableRecord(t *testing.T) {
	db := openTestDB(t)
	if err := db.PutUnit(&UnitEntry{PkgHash: 1, Pointer: UnitPointer{BlobKey: 101}}); err != nil {
		t.Fatalf("PutUnit() error = %v", err)
	}
	// Overwrite pkgHash 2's "unit" record with garbage too short to decode
	// as a UnitPointer, simulating a corrupt or foreign-schema entry —
	// bypassing PutUnit, which would refuse to write anything this
	// malformed itself.
	if err := db.bolt.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketUnit).Put(hashKey(2), []byte{0xff, 0xff})
	}); err != nil {
		t.Fatalf("write undecodable unit record: %v", err)
	}

	marks := make(map[uint64]struct{})
	skipped, err := db.CollectBlobKeys(marks)
	if err != nil {
		t.Fatalf("CollectBlobKeys() error = %v", err)
	}
	if skipped != 1 {
		t.Fatalf("CollectBlobKeys() skipped = %d, want 1", skipped)
	}
	if _, ok := marks[101]; !ok {
		t.Error("CollectBlobKeys() marks missing the decodable record's BlobKey 101")
	}
	if len(marks) != 1 {
		t.Errorf("CollectBlobKeys() marks = %v, want only the decodable record's BlobKey", marks)
	}
}

// TestCompact_ShrinksFileAndPreservesData verifies Compact both reclaims
// space bbolt's freelist never returns to the OS on its own (see the
// package doc) and leaves every record intact and queryable afterward.
func TestCompact_ShrinksFileAndPreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	// Write, then overwrite, a large number of entries so the file grows
	// well past what its live data alone would need — the same shape a
	// schema-wipe full rebuild leaves behind.
	const n = 500
	for round := 0; round < 3; round++ {
		entries := make([]UnitEntry, n)
		for i := 0; i < n; i++ {
			entries[i] = UnitEntry{
				PkgHash: uint64(i),
				Pointer: UnitPointer{BlobKey: uint64(i), ContentHash: uint64(round)},
				Index: PackageIndexEntries{
					Names: []NameEntry{{Name: fmt.Sprintf("Symbol%d", i), IDHash: uint64(i)}},
				},
			}
		}
		if err := db.PutUnitsBatch(entries); err != nil {
			t.Fatalf("PutUnitsBatch() round %d error = %v", round, err)
		}
	}

	fiBefore, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() before Compact: %v", err)
	}

	if err := db.Compact(); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}

	fiAfter, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() after Compact: %v", err)
	}
	if fiAfter.Size() >= fiBefore.Size() {
		t.Errorf("file size after Compact = %d, want smaller than before (%d)", fiAfter.Size(), fiBefore.Size())
	}

	// Data survives: every unit pointer decodes back correctly through the
	// same (reopened, post-rename) *bbolt.DB handle.
	for i := 0; i < n; i++ {
		p, err := db.GetUnit(context.Background(), uint64(i))
		if err != nil {
			t.Fatalf("GetUnit(%d) after Compact: %v", i, err)
		}
		if p.BlobKey != uint64(i) {
			t.Errorf("GetUnit(%d) after Compact BlobKey = %d, want %d", i, p.BlobKey, i)
		}
	}
}

// TestCompact_ReadOnlyHandleErrors verifies Compact refuses to run on a
// read-only handle: it would otherwise try to replace a file this handle
// has no exclusive claim to.
func TestCompact_ReadOnlyHandleErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	ro, err := OpenReadOnlyTimeout(path, openTimeout)
	if err != nil {
		t.Fatalf("OpenReadOnlyTimeout() error = %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	if err := ro.Compact(); err == nil {
		t.Fatal("Compact() on a read-only handle succeeded, want an error")
	}
}

// TestCompact_ReopensEvenWhenClosingOriginalFails verifies Compact's own
// documented contract: a caller is left with a usable db.bolt handle even
// when closing the original, pre-compaction file fails — not just when
// everything up to that point succeeds (see L1 in
// audit-silent-failures.md). Exercised through replaceWithCompacted
// directly with an injected closeOrig, since a genuine bbolt Close failure
// is not reproducible from outside the package: closing an already-closed
// *bbolt.DB is itself a documented no-op that reports success, not an
// error.
func TestCompact_ReopensEvenWhenClosingOriginalFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.PutUnit(&UnitEntry{PkgHash: 1, Pointer: UnitPointer{BlobKey: 7}}); err != nil {
		t.Fatalf("PutUnit() error = %v", err)
	}

	tmpPath := path + ".compact-tmp"
	dst, err := bbolt.Open(tmpPath, 0o600, nil)
	if err != nil {
		t.Fatalf("open compact temp file: %v", err)
	}
	if err := bbolt.Compact(dst, db.bolt, 0); err != nil {
		t.Fatalf("bbolt.Compact: %v", err)
	}
	if err := dst.Close(); err != nil {
		t.Fatalf("close compact temp file: %v", err)
	}

	wantErr := errors.New("simulated close failure")
	closeErr := db.replaceWithCompacted(tmpPath, func() error {
		// Actually close the real handle first, so its OS-level lock is
		// genuinely released (matching what a real bbolt Close failure
		// still does in practice — see db.go's close(): funlock and
		// file.Close() both run even when an earlier step, e.g. munmap,
		// reported an error) — only the RETURNED error is synthetic.
		_ = db.bolt.Close()
		return wantErr
	})
	if !errors.Is(closeErr, wantErr) {
		t.Fatalf("replaceWithCompacted() error = %v, want it to wrap %v", closeErr, wantErr)
	}

	// The whole point: db.bolt must be a live, usable handle despite
	// closeOrig having failed, exactly as Compact's own doc promises.
	if _, err := db.GetUnit(context.Background(), 1); err != nil {
		t.Errorf("GetUnit(1) after a failed-close Compact = %v, want the original record to still be readable through the reopened handle", err)
	}
	if err := db.Close(); err != nil {
		t.Errorf("Close() on the reopened handle error = %v", err)
	}
}
