package index

import (
	"go/types"
	"hash/fnv"
	"log"

	"golang.org/x/tools/go/gcexportdata"
)

// positionFreeHash returns the hash of what export, the export data of tpkg,
// says apart from positions, zero if export is empty or that cannot be told.
//
// Importers are keyed on it, so that an edit which only moves declarations
// does not check them again. Their export data keeps the positions it copied
// from tpkg: navigation reads the declaring package's own record instead.
func positionFreeHash(tpkg *types.Package, export []byte) (hash uint64) {
	if len(export) == 0 {
		return 0
	}
	// The same writer that panics on a package it cannot export; see
	// writeAndValidateExport.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("index: hash export data of %s panicked: %v", tpkg.Path(), r)
			hash = 0
		}
	}()
	// Hash the same export format, with every position written as none.
	h := fnv.New64a()
	if err := gcexportdata.Write(h, nil, tpkg); err != nil {
		log.Printf("index: hash export data of %s: %v", tpkg.Path(), err)
		return 0
	}
	return h.Sum64()
}

// exportHashOf returns the [store.UnitPointer].ExportHash of a package whose
// export data is export: apiHash, or the hash of the data itself if apiHash
// is zero.
func exportHashOf(export []byte, apiHash uint64) uint64 {
	if len(export) == 0 || apiHash == 0 {
		return hashExport(export)
	}
	return apiHash
}
