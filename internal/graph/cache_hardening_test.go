package graph

// This file regression-tests a fix to audit-silent-failures.md's M4: the
// shared graph cache key had no go.mod/go.sum content hash and no
// environment fingerprint, so a worktree on a different branch (or a
// differently-configured environment) could be served a contaminated
// snapshot from LoadCacheFor with no way to detect the mismatch before
// revalidateGraph eventually corrected it in the background.

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestLoadCache_RejectsModuleFilesOtherThanThoseSaved covers what Stale's
// mtime comparison misses between worktrees sharing a cache: a module file
// with other content, or a new one, neither newer than the cache.
func TestLoadCache_RejectsModuleFilesOtherThanThoseSaved(t *testing.T) {
	const goMod = "module example.com/modchange\n\ngo 1.26\n"
	for name, tt := range map[string]struct{ file, content string }{
		"go.mod rewritten": {"go.mod", goMod + "\nrequire example.com/other v1.0.0\n"},
		"go.work appeared": {"go.work", "go 1.26\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			withTestCacheDir(t)
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(goMod), 0o600); err != nil {
				t.Fatalf("write go.mod: %v", err)
			}
			// The fingerprint Load would set here, so that only the module files differ.
			snap := &Snapshot{Packages: map[string]*Package{}, buildFlagsFP: buildFlagsFingerprint(nil, os.Environ())}
			patterns := []string{"./..."}
			if err := SaveCache(root, patterns, nil, snap); err != nil {
				t.Fatalf("SaveCache: %v", err)
			}
			if _, ok := LoadCacheFor(t.Context(), Options{Dir: root}, patterns); !ok {
				t.Fatal("LoadCacheFor = not ok before the module files changed, want a hit")
			}

			path := filepath.Join(root, tt.file)
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatalf("write %s: %v", tt.file, err)
			}
			past := time.Now().Add(-time.Hour)
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatalf("chtimes %s: %v", tt.file, err)
			}
			if _, ok := LoadCacheFor(t.Context(), Options{Dir: root}, patterns); ok {
				t.Errorf("LoadCacheFor = ok with %s changed, want a miss", tt.file)
			}
		})
	}
}

// TestLoadCache_RejectsBuildFlagsFingerprintMismatch checks that LoadCacheFor
// computes the fingerprint of the current environment rather than trusting the
// saved one.
func TestLoadCache_RejectsBuildFlagsFingerprintMismatch(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "simple"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	withTestCacheDir(t)

	snap := loadTestdata(t)
	patterns := []string{"./..."}
	if err := SaveCache(root, patterns, nil, snap); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	if _, ok := LoadCacheFor(t.Context(), Options{Dir: root}, patterns); !ok {
		t.Fatal("LoadCacheFor = not ok immediately after SaveCache with the environment unchanged, want a hit")
	}

	goarch := "arm64"
	if runtime.GOARCH == goarch {
		goarch = "amd64"
	}
	t.Setenv("GOARCH", goarch)

	if _, ok := LoadCacheFor(t.Context(), Options{Dir: root}, patterns); ok {
		t.Error("LoadCacheFor = ok despite GOARCH differing from the environment SaveCache ran under, want a miss")
	}
}
