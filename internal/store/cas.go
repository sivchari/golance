package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// CAS stores immutable blobs by content key. An index that adopts existing
// blobs coordinates with cleanup using [CAS.BeginIndexWrite].
type CAS struct {
	dir    string
	shards [256]atomic.Bool // directories already created by this handle
}

// OpenCAS returns a CAS rooted at dir, creating dir if it does not exist.
// dir is typically <cache>/golance/cas-<repoKey> (see internal/server's
// repoKey): every worktree of a repository shares one CAS directory, since
// a blob's key already captures everything about its content — nothing
// about the reader's own root leaks into it (see Options.RelativePaths).
func OpenCAS(dir string) (*CAS, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("store: create CAS directory %s: %w", dir, err)
	}
	return &CAS{dir: dir}, nil
}

// Dir returns the directory containing the blobs.
func (c *CAS) Dir() string { return c.dir }

// membersDirName is the CAS-directory-relative folder holding one marker
// file per index database that has ever recorded this directory as its own
// via DB.PutCASDir (see recordCASMember/CASMembers). internal/server's CAS
// GC reads it to build its candidate set for "every other database sharing
// this CAS" before ever trying to open any of them: an index database's own
// on-disk path is a deterministic function of its workspace root, not of
// its CAS directory (see internal/server's indexDBFile/casDir), so nothing
// about a database's path or filename can answer that question, and a
// database GC cannot open at all could otherwise never be attributed to a
// CAS by reading its content either.
const membersDirName = ".members"

// memberTempPrefix names a marker still being written.
const memberTempPrefix = "tmp-"

// recordCASMember makes dbPath discoverable by CASMembers. A deleted
// database can leave a stale marker, which callers of CASMembers tolerate.
func recordCASMember(dir, dbPath string) error {
	membersDir := filepath.Join(dir, membersDirName)
	h := sha256.Sum256([]byte(dbPath))
	markerPath := filepath.Join(membersDir, fmt.Sprintf("%x", h[:16]))
	if data, err := os.ReadFile(filepath.Clean(markerPath)); err == nil && string(data) == dbPath {
		return nil
	}
	if err := os.MkdirAll(membersDir, 0o750); err != nil {
		return fmt.Errorf("store: create CAS members directory %s: %w", membersDir, err)
	}
	if err := writeMember(membersDir, markerPath, dbPath); err != nil {
		return fmt.Errorf("store: write CAS member marker %s: %w", markerPath, err)
	}
	return nil
}

// writeMember writes dbPath to a temporary file in dir and renames it to
// markerPath: a marker cut short would name no database, and the GC would
// sweep what the real one refers to.
func writeMember(dir, markerPath, dbPath string) (err error) {
	tmp, err := os.CreateTemp(dir, memberTempPrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(tmp.Name()))
		}
	}()
	if _, err := tmp.WriteString(dbPath); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), markerPath)
}

// CASMembers lists the databases that recorded dir via [DB.PutCASDir].
// An absent members directory means no registrations. An unreadable marker
// leaves membership unknown, so callers must not sweep a partial list.
//
// A returned path is a candidate, not a guarantee: it may no longer exist
// (its database file was since removed) or, in the unlikely event dbPath
// was reused for an unrelated root, may since have recorded a different
// CASDir. A caller that manages to open the path should still confirm via
// (*DB).CASDir before trusting its contents (see internal/server's
// collectOtherCASMarks).
func CASMembers(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, membersDirName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("store: list CAS members %s: %w", dir, err)
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), memberTempPrefix) {
			continue
		}
		data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, membersDirName, e.Name())))
		if err != nil {
			return nil, fmt.Errorf("store: read CAS member marker: %w", err)
		}
		paths = append(paths, string(data))
	}
	return paths, nil
}

// blobPath returns the on-disk path for key, sharded two hex digits deep so
// no single directory ends up with one entry per package in a large
// workspace.
func (c *CAS) blobPath(key uint64) string {
	hex := fmt.Sprintf("%016x", key)
	return filepath.Join(c.dir, hex[:2], hex[2:]+".blob")
}

// Has reports whether key's blob exists. Callers that only need to confirm
// presence — e.g. a revalidation pass that can otherwise skip decoding —
// should prefer this over Get to avoid an unnecessary read.
func (c *CAS) Has(key uint64) bool {
	_, err := os.Stat(c.blobPath(key))
	return err == nil
}

// Get returns key's blob. A missing blob is reported as ok=false.
func (c *CAS) Get(ctx context.Context, key uint64) (blob []byte, ok bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(filepath.Clean(c.blobPath(key)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: read CAS blob %x: %w", key, err)
	}
	return data, true, nil
}

// Put writes blob to a temporary file beside the destination, then renames
// it over key. Each reader sees a complete blob even while another writes.
func (c *CAS) Put(key uint64, blob []byte) error {
	path := c.blobPath(key)
	dir := filepath.Dir(path)
	shard := &c.shards[key>>56]
	var tmp *os.File
	var err error
	if shard.Load() {
		tmp, err = os.CreateTemp(dir, "tmp-*.blob")
	}
	// A cache cleanup outside this process may have removed the directory.
	if tmp == nil && (err == nil || errors.Is(err, os.ErrNotExist)) {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("store: create CAS shard %s: %w", dir, err)
		}
		shard.Store(true)
		tmp, err = os.CreateTemp(dir, "tmp-*.blob")
	}
	if err != nil {
		return fmt.Errorf("store: create CAS temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	_, writeErr := tmp.Write(blob)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if writeErr != nil {
			return fmt.Errorf("store: write CAS blob %x: %w", key, writeErr)
		}
		return fmt.Errorf("store: close CAS temp file for %x: %w", key, closeErr)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("store: rename CAS blob %x into place: %w", key, err)
	}
	return nil
}

// gcStampFile records the last time GC actually walked the CAS directory, so
// MaybeGC can bound how often that happens.
const gcStampFile = ".gc-stamp"

// Default GC constants: deliberately conservative and not flag-configurable
// for v0.1, mirroring GOCACHE's own unconfigurable defaults.
const (
	// GCInterval is the minimum interval between ordinary index sweeps.
	GCInterval = 24 * time.Hour
	// GraceWindow is how recently an unreferenced blob may have been
	// written before a sweep can remove it. Retaining recent blobs lets
	// the index reuse them when files return to a previous version.
	GraceWindow = 48 * time.Hour
)

// GCStats summarizes a cache sweep.
type GCStats struct {
	SweptCount int
	SweptBytes int64
	KeptCount  int
	KeptBytes  int64
	Duration   time.Duration
}

// GCAged removes blobs last written more than maxAge before now.
// It is for caches whose blobs are never referenced by index databases.
func (c *CAS) GCAged(now time.Time, maxAge time.Duration) (GCStats, error) {
	return c.sweep(now, nil, maxAge, removeBlobs)
}

type expiredBlob struct {
	path string
	size int64
}

// sweep checks age and liveness outside the lock before removing a batch.
func (c *CAS) sweep(now time.Time, marks map[uint64]struct{}, grace time.Duration, remove func([]expiredBlob, *GCStats) error) (GCStats, error) {
	const batchSize = 16
	start := time.Now()
	var stats GCStats
	batch := make([]expiredBlob, 0, batchSize)
	cutoff := now.Add(-grace)
	shards, err := os.ReadDir(c.dir)
	if err != nil {
		return stats, fmt.Errorf("store: list CAS directory: %w", err)
	}
	for _, shard := range shards {
		if !shard.IsDir() {
			continue
		}
		shardPath := filepath.Join(c.dir, shard.Name())
		entries, err := os.ReadDir(shardPath)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			key, ok := blobKeyFromFilename(shard.Name(), e.Name())
			if !ok && !isOrphanedPutTempFile(e.Name()) {
				continue
			}
			_, referenced := marks[key]
			size, expired := stats.expiredSize(e, cutoff, ok, ok && referenced)
			if !expired {
				continue
			}
			batch = append(batch, expiredBlob{path: filepath.Join(shardPath, e.Name()), size: size})
			if len(batch) == batchSize {
				if err := remove(batch, &stats); err != nil {
					return stats, err
				}
				batch = batch[:0]
			}
		}
	}
	if len(batch) > 0 {
		if err := remove(batch, &stats); err != nil {
			return stats, err
		}
	}
	stats.Duration = time.Since(start)
	return stats, nil
}

func (s *GCStats) expiredSize(e os.DirEntry, cutoff time.Time, blob, referenced bool) (int64, bool) {
	fi, err := e.Info()
	if err != nil {
		return 0, false
	}
	if !referenced && !fi.ModTime().After(cutoff) {
		return fi.Size(), true
	}
	if blob {
		s.KeptCount++
		s.KeptBytes += fi.Size()
	}
	return 0, false
}

// isOrphanedPutTempFile reports whether name matches the "tmp-*.blob"
// pattern (*CAS).Put stages a write under, in the same shard directory,
// before renaming it into its final blobPath. blobKeyFromFilename never
// matches this shape (its 16 hex digits can never start with "tmp-"), so
// without this check a temp file left behind by a process that crashed
// between CreateTemp and Rename would never be swept at all, no matter how
// old — silently accumulating one leftover file per interrupted Put across
// the lifetime of a shared CAS directory.
func isOrphanedPutTempFile(name string) bool {
	return strings.HasPrefix(name, "tmp-") && strings.HasSuffix(name, ".blob")
}

func removeBlobs(batch []expiredBlob, stats *GCStats) error {
	for _, blob := range batch {
		if os.Remove(blob.path) == nil {
			stats.SweptCount++
			stats.SweptBytes += blob.size
		}
	}
	return nil
}

// MaybeGCAged runs GCAged at most once per interval.
func (c *CAS) MaybeGCAged(now time.Time, maxAge, interval time.Duration) (stats GCStats, ran bool, err error) {
	stampPath := filepath.Join(c.dir, gcStampFile)
	if fi, err := os.Stat(stampPath); err == nil && now.Sub(fi.ModTime()) < interval {
		return GCStats{}, false, nil
	}
	if err := os.WriteFile(stampPath, nil, 0o600); err != nil {
		return GCStats{}, false, fmt.Errorf("store: write CAS GC stamp: %w", err)
	}
	stats, err = c.GCAged(now, maxAge)
	return stats, true, err
}

// blobKeyFromFilename recovers the uint64 key [CAS.blobPath] encoded into
// shardName/fileName (the inverse of blobPath's own "hex[:2]/hex[2:].blob"
// split), reporting ok=false for any directory entry that is not one of
// this CAS's own blob files (e.g. gcStampFile) rather than erroring — GC
// must tolerate whatever else has ever been written into this directory.
func blobKeyFromFilename(shardName, fileName string) (key uint64, ok bool) {
	hex, found := strings.CutSuffix(fileName, ".blob")
	if !found || len(shardName) != 2 || len(hex) != 14 {
		return 0, false
	}
	key, err := strconv.ParseUint(shardName+hex, 16, 64)
	if err != nil {
		return 0, false
	}
	return key, true
}
