package index

import (
	"context"
	"sync"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// hashReader reads the content a comparison hashes; tests observe it, and so
// must not run in parallel.
var hashReader FileReader = readFileDisk

// StatRefresh holds the file stats a comparison found out of date although the
// content they stand for was not, so that the next one need not read it again.
type StatRefresh struct {
	db *store.DB

	mu    sync.Mutex
	units []store.UnitPointerReplacement
}

// add notes that the unit recording old, whose content is unchanged, was found
// with files.
func (r *StatRefresh) add(pkgHash uint64, old *store.UnitPointer, files []store.FileStat) {
	refreshed := *old
	refreshed.Files = files
	r.mu.Lock()
	defer r.mu.Unlock()
	r.units = append(r.units, store.UnitPointerReplacement{PkgHash: pkgHash, Old: *old, New: refreshed})
}

// Write records the stats in one transaction, leaving alone any unit written
// since it was compared, and returns how many units it wrote. A nil or empty
// StatRefresh writes nothing.
func (r *StatRefresh) Write() (int, error) {
	if r == nil {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.units) == 0 {
		return 0, nil
	}
	return r.db.ReplaceUnitPointers(r.units)
}

// CompareStale is RevalidateStale, also returning the stats worth recording in
// db. It does not write them itself.
func CompareStale(ctx context.Context, snap *graph.Snapshot, db *store.DB, toolchainFP, buildFlagsFP string, relative bool) (stale []string, wholeDBStale bool, refresh *StatRefresh, err error) {
	refresh = &StatRefresh{db: db}
	stale, wholeDBStale, err = revalidateImpl(ctx, snap, db, toolchainFP, resolveBuildFlagsFingerprint(snap, buildFlagsFP), relative, refresh)
	return stale, wholeDBStale, refresh, err
}
