package store

import (
	"path/filepath"
	"testing"
)

// The set of units without export data is kept by every write and read again
// when the database is opened.
func TestDB_Withheld_FollowsUnitWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	with := UnitPointer{BlobKey: 1, ExportHash: NoExportHash}
	without := UnitPointer{BlobKey: 2, ExportHash: 7}
	replace := func(old, updated UnitPointer) func() error {
		return func() error {
			_, err := db.ReplaceUnitPointers([]UnitPointerReplacement{{PkgHash: 2, Old: old, New: updated}})
			return err
		}
	}
	steps := []struct {
		name  string
		write func() error
		want  []uint64
	}{
		{"a unit without export data", func() error { return db.PutUnit(&UnitEntry{PkgHash: 1, Pointer: with}) }, []uint64{1}},
		{"pointers healing one and withholding another", func() error {
			return db.PutUnitPointersBatch(map[uint64]UnitPointer{1: without, 2: with})
		}, []uint64{2}},
		{"a replacement of another state", replace(without, without), []uint64{2}},
		{"a replacement healing the last", replace(with, without), nil},
		{"a batch withholding one", func() error {
			return db.PutUnitsBatch([]UnitEntry{{PkgHash: 3, Pointer: with}, {PkgHash: 4, Pointer: without}})
		}, []uint64{3}},
	}
	check := func(t *testing.T, set *UnitSet, want []uint64) {
		t.Helper()
		if set.Len() != len(want) {
			t.Errorf("Withheld().Len() = %d, want %d", set.Len(), len(want))
		}
		for _, h := range want {
			if !set.Has(h) {
				t.Errorf("Withheld().Has(%d) = false, want true", h)
			}
		}
	}

	check(t, db.Withheld(), nil)
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			if err := step.write(); err != nil {
				t.Fatalf("write: %v", err)
			}
			check(t, db.Withheld(), step.want)
		})
	}

	held := db.Withheld()
	if err := db.PutUnit(&UnitEntry{PkgHash: 3, Pointer: with}); err != nil {
		t.Fatalf("PutUnit: %v", err)
	}
	if db.Withheld() != held {
		t.Error("Withheld() is another set after a write that changes nothing in it")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	readOnly := func(path string) (*DB, error) { return OpenReadOnlyTimeout(path, openTimeout) }
	for name, open := range map[string]func(string) (*DB, error){"Open": Open, "OpenReadOnlyTimeout": readOnly} {
		reopened, err := open(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		check(t, reopened.Withheld(), []uint64{3})
		if err := reopened.Close(); err != nil {
			t.Fatalf("Close after %s: %v", name, err)
		}
	}
}
