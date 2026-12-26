package store

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"maps"

	"go.etcd.io/bbolt"
)

// NoExportHash is the [UnitPointer.ExportHash] of a unit whose package has no
// export data: the hash of no bytes.
var NoExportHash = fnv.New64a().Sum64()

// UnitSet is a set of units by package hash. It never changes, and nil is the
// empty set.
type UnitSet struct {
	hashes map[uint64]struct{}
}

// Len returns the number of units in s.
func (s *UnitSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.hashes)
}

// Has reports whether s holds the unit of pkgHash.
func (s *UnitSet) Has(pkgHash uint64) bool {
	if s == nil {
		return false
	}
	_, ok := s.hashes[pkgHash]
	return ok
}

// with returns s with each unit of changes added or, where the value is false,
// removed. It returns s itself if there are no changes.
func (s *UnitSet) with(changes map[uint64]bool) *UnitSet {
	if len(changes) == 0 {
		return s
	}
	hashes := make(map[uint64]struct{}, s.Len()+len(changes))
	if s != nil {
		maps.Copy(hashes, s.hashes)
	}
	for h, add := range changes {
		if add {
			hashes[h] = struct{}{}
		} else {
			delete(hashes, h)
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	return &UnitSet{hashes: hashes}
}

// Withheld returns the units recorded without export data.
//
// It is read from the database when that is opened and kept in step with every
// write, so asking reads nothing. The same set is returned until it changes.
func (db *DB) Withheld() *UnitSet { return db.withheld.Load() }

// UnitReads returns how many times [DB.GetUnit] has read the database.
func (db *DB) UnitReads() uint64 { return db.unitReads.Load() }

// loadWithheld builds what [DB.Withheld] returns from the unit records.
func (db *DB) loadWithheld() error {
	found := make(map[uint64]bool)
	err := db.bolt.View(func(tx *bbolt.Tx) error {
		units := tx.Bucket(bucketUnit)
		if units == nil {
			return nil
		}
		return units.ForEach(func(k, v []byte) error {
			// Only the export hash is read, where encodeUnitPointer puts it.
			if len(k) == 8 && len(v) >= 24 && binary.LittleEndian.Uint64(v[16:24]) == NoExportHash {
				found[binary.BigEndian.Uint64(k)] = true
			}
			return nil
		})
	})
	if err != nil {
		return fmt.Errorf("store: read units without export data: %w", err)
	}
	db.withheld.Store((*UnitSet)(nil).with(found))
	return nil
}

// updateUnits runs fn in one write transaction, in which fn writes unit
// records through put, and keeps [DB.Withheld] in step with them.
//
// A unit is in the set from before its record says it has no export data, so
// that no reader finds such a record and not the unit in the set.
func (db *DB) updateUnits(fn func(tx *bbolt.Tx, put func(pkgHash uint64, p UnitPointer) error) error) error {
	db.unitWrites.Lock()
	defer db.unitWrites.Unlock()

	before := db.withheld.Load()
	added, removed := make(map[uint64]bool), make(map[uint64]bool)
	err := db.bolt.Update(func(tx *bbolt.Tx) error {
		units := tx.Bucket(bucketUnit)
		put := func(pkgHash uint64, p UnitPointer) error {
			delete(added, pkgHash)
			delete(removed, pkgHash)
			switch withheld := p.ExportHash == NoExportHash; {
			case withheld && !before.Has(pkgHash):
				added[pkgHash] = true
			case !withheld && before.Has(pkgHash):
				removed[pkgHash] = false
			}
			return units.Put(hashKey(pkgHash), encodeUnitPointer(&p))
		}
		if err := fn(tx, put); err != nil {
			return err
		}
		db.withheld.Store(before.with(added))
		return nil
	})
	if err != nil {
		db.withheld.Store(before)
		return err
	}
	db.withheld.Store(db.withheld.Load().with(removed))
	return nil
}
