package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	indexLockFile  = ".index-lock"
	sweepTokenFile = ".sweep-token"
)

var errSweepInterrupted = errors.New("store: index changed during CAS sweep")

// BeginIndexWrite protects the adoption of existing CAS blobs by an index.
// Hold the returned release function through the database commit.
func (c *CAS) BeginIndexWrite(ctx context.Context) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !indexLocks {
		return func() {}, nil
	}

	f, err := c.openIndexLock()
	if err != nil {
		return nil, err
	}
	for {
		err = tryIndexLock(f, false)
		if !errors.Is(err, errSweepInterrupted) {
			break
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("store: lock CAS for index update: %w", err)
	}
	release = func() {
		_ = unlockIndex(f)
		_ = f.Close()
	}
	if err := os.Remove(filepath.Join(c.dir, sweepTokenFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		release()
		return nil, fmt.Errorf("store: invalidate CAS sweep: %w", err)
	}
	return release, nil
}

// SweepIndex collects the live blobs and removes old, unreferenced ones.
// collect must report an incomplete mark set as false. A writer invalidates
// the marks even if it releases its lock before the next deletion batch.
func (c *CAS) SweepIndex(now time.Time, force bool, collect func() (map[uint64]struct{}, bool)) (stats GCStats, ran bool, err error) {
	stampPath := filepath.Join(c.dir, gcStampFile)
	recentSweep := func() bool {
		fi, err := os.Stat(stampPath)
		return err == nil && now.Sub(fi.ModTime()) < GCInterval
	}
	if !indexLocks || (!force && recentSweep()) {
		return GCStats{}, false, nil
	}

	f, err := c.openIndexLock()
	if err != nil {
		return GCStats{}, false, err
	}
	defer func() { _ = f.Close() }()

	tokenPath := filepath.Join(c.dir, sweepTokenFile)
	token := rand.Text()
	err = withIndexSweepLock(f, func() error {
		if !force && recentSweep() {
			return errSweepInterrupted
		}
		return os.WriteFile(tokenPath, []byte(token), 0o600)
	})
	if err != nil {
		return indexSweepResult(GCStats{}, err)
	}
	marks, ok := collect()
	if !ok {
		return GCStats{}, false, nil
	}

	if err := withSweepToken(f, tokenPath, token, nil); err != nil {
		return indexSweepResult(GCStats{}, err)
	}
	stats, err = c.sweep(now, marks, GraceWindow, func(batch []expiredBlob, stats *GCStats) error {
		return withSweepToken(f, tokenPath, token, func() error { return removeBlobs(batch, stats) })
	})
	if err == nil {
		err = withSweepToken(f, tokenPath, token, func() error {
			if err := os.Remove(tokenPath); err != nil {
				return err
			}
			if force {
				return nil
			}
			return os.WriteFile(stampPath, nil, 0o600)
		})
	}
	return indexSweepResult(stats, err)
}

func withSweepToken(f *os.File, path, token string, run func() error) error {
	return withIndexSweepLock(f, func() error {
		current, err := os.ReadFile(filepath.Clean(path))
		switch {
		case errors.Is(err, os.ErrNotExist):
			return errSweepInterrupted
		case err != nil:
			return err
		case string(current) != token:
			return errSweepInterrupted
		}
		if run != nil {
			return run()
		}
		return nil
	})
}

func (c *CAS) openIndexLock() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(c.dir, indexLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: open CAS index lock: %w", err)
	}
	return f, nil
}

func withIndexSweepLock(f *os.File, run func() error) (err error) {
	if err := tryIndexLock(f, true); err != nil {
		return err
	}
	defer func() {
		if unlockErr := unlockIndex(f); unlockErr != nil {
			err = fmt.Errorf("store: unlock CAS sweep: %w", unlockErr)
		}
	}()
	return run()
}

func indexSweepResult(stats GCStats, err error) (GCStats, bool, error) {
	if err == nil {
		return stats, true, nil
	}
	if errors.Is(err, errSweepInterrupted) {
		return GCStats{}, false, nil
	}
	return GCStats{}, false, fmt.Errorf("store: sweep indexed CAS: %w", err)
}
