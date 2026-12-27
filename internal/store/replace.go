package store

import (
	"bytes"
	"fmt"

	"go.etcd.io/bbolt"
)

// UnitPointerReplacement is a unit pointer to write over the one it was made
// from.
type UnitPointerReplacement struct {
	PkgHash  uint64
	Old, New UnitPointer
}

// ReplaceUnitPointers writes, in one transaction, the New pointer of each
// replacement whose unit still records Old, and returns how many it wrote. A
// unit written in the meantime keeps what was written.
func (db *DB) ReplaceUnitPointers(rs []UnitPointerReplacement) (int, error) {
	written := 0
	err := db.updateUnits(func(tx *bbolt.Tx, put func(uint64, UnitPointer) error) error {
		units := tx.Bucket(bucketUnit)
		for i := range rs {
			key := hashKey(rs[i].PkgHash)
			if !bytes.Equal(units.Get(key), encodeUnitPointer(&rs[i].Old)) {
				continue
			}
			if err := put(rs[i].PkgHash, rs[i].New); err != nil {
				return err
			}
			written++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("store: replace unit pointers: %w", err)
	}
	return written, nil
}
