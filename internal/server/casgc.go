package server

import (
	"errors"
	"os"
	"time"

	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/store"
)

// otherDBOpenTimeout limits how long GC waits for another index writer.
const otherDBOpenTimeout = 50 * time.Millisecond

// RunCASGC marks blobs referenced by ownDB and other databases registered
// with casPath. If membership or any live database's marks are incomplete,
// the sweep is deferred even when force bypasses the interval throttle.
func RunCASGC(logf func(format string, args ...any), casPath, ownPath string, ownDB *store.DB, force bool) (stats store.GCStats, ran bool) {
	if ownDB == nil {
		return store.GCStats{}, false
	}
	cas, err := store.OpenCAS(casPath)
	if err != nil {
		logf("golance: cas gc: open CAS %s: %v", casPath, err)
		return store.GCStats{}, false
	}

	marks := make(map[uint64]struct{})
	skippedOwn, err := ownDB.CollectBlobKeys(marks)
	if err != nil {
		logf("golance: cas gc: collect own blob keys: %v", err)
		return store.GCStats{}, false
	}
	unreadable := collectOtherCASMarks(logf, casPath, ownPath, marks)
	if skippedOwn > 0 {
		logf("golance: cas gc: %d undecodable unit record(s) in this session's own index database; its mark set is incomplete until it is rebuilt",
			skippedOwn)
		unreadable += skippedOwn
	}
	if unreadable > 0 {
		logf("golance: cas gc: deferred: incomplete mark set (%d errors)", unreadable)
		return store.GCStats{}, false
	}

	now := time.Now()
	if force {
		stats, err = cas.GC(now, marks)
		ran = true
	} else {
		stats, ran, err = cas.MaybeGC(now, marks)
	}
	if err != nil {
		logf("golance: cas gc: %v", err)
		return store.GCStats{}, false
	}
	if !ran {
		return store.GCStats{}, false
	}
	logf("golance: cas gc: swept=%d swept_bytes=%d kept=%d kept_bytes=%d duration=%s",
		stats.SweptCount, stats.SweptBytes, stats.KeptCount, stats.KeptBytes, stats.Duration)
	return stats, true
}

// runStartupCASGC opportunistically sweeps the dependency export-data cache
// and root's CAS directory in the background: see RunCASGC's own doc for the
// latter's mark-and-sweep design. This is a no-op most of the time —
// depexport.GCInterval and store.GCInterval throttle the actual directory
// walks — and never blocks request handling or index building;
// loadWorkspaceAsync backgrounds this call, separate from itself,
// specifically so it cannot delay anything else. Without an open index
// (tryWarmOpen/buildIndex both failed) root's directory is left alone: there
// is nothing to build a mark set from.
func (s *Server) runStartupCASGC(root string) {
	// By age alone: nothing records what refers to a dependency's export data,
	// which is computed again on a miss. Here rather than in the indexer,
	// whose exit the index's readiness waits for.
	if s.depExportCAS != nil {
		if stats, ran, err := s.depExportCAS.MaybeGCAged(time.Now(), depexport.GCMaxAge, depexport.GCInterval); err != nil {
			s.logger.Printf("golance: dependency export cache gc: %v", err)
		} else if ran {
			s.logger.Printf("golance: dependency export cache gc: swept=%d swept_bytes=%d kept=%d kept_bytes=%d duration=%s",
				stats.SweptCount, stats.SweptBytes, stats.KeptCount, stats.KeptBytes, stats.Duration)
		}
	}
	idx := s.idx.Load()
	if idx == nil {
		return
	}
	RunCASGC(s.logger.Printf, casDir(root), s.dbPath(root), idx.db, false)
}

// collectOtherCASMarks adds the other databases' blob keys to marks and
// counts errors that make the set incomplete. Removed or corrupt databases
// contribute nothing. A locked database may still reference live blobs.
func collectOtherCASMarks(logf func(format string, args ...any), casPath, ownPath string, marks map[uint64]struct{}) (unreadable int) {
	candidates, err := store.CASMembers(casPath)
	if err != nil {
		logf("golance: cas gc: %v", err)
		return 1
	}
	for _, path := range candidates {
		if path == ownPath {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				unreadable++
				logf("golance: cas gc: stat member database: %v", err)
			}
			continue
		}
		db, err := store.OpenReadOnlyTimeout(path, otherDBOpenTimeout)
		if err != nil {
			if store.IsLocked(err) {
				unreadable++
				logf("golance: cas gc: %s locked by another live session; deferring this round: %v", path, err)
			} else {
				logf("golance: cas gc: %s is not a usable index database, excluding it from this round: %v", path, err)
			}
			continue
		}
		dir, err := db.CASDir()
		switch {
		case err == nil && dir == casPath:
			if skipped, collectErr := db.CollectBlobKeys(marks); collectErr != nil || skipped > 0 {
				unreadable++
				if collectErr != nil {
					logf("golance: cas gc: %s: read unit records: %v", path, collectErr)
				} else {
					logf("golance: cas gc: %s: %d undecodable unit record(s); deferring this round", path, skipped)
				}
			}
		case err != nil && !errors.Is(err, store.ErrNotFound):
			unreadable++
			logf("golance: cas gc: %s: read CAS directory: %v", path, err)
		}
		_ = db.Close()
	}
	return unreadable
}
