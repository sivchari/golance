package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/server"
	"github.com/sivchari/golance/internal/store"
)

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"-version"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(-version) code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "golance") {
		t.Fatalf("run(-version) stdout = %q, want it to mention golance", stdout.String())
	}
}

func TestRunUnknownFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"-does-not-exist"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run(-does-not-exist) code = %d, want 2", code)
	}
}

func TestRunUnexpectedArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"bogus-positional-arg"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run(bogus-positional-arg) code = %d, want 2", code)
	}
}

// isolateUserCache points os.UserCacheDir, under which a server opens its
// caches, at an empty directory for the length of t.
func isolateUserCache(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	// os.UserCacheDir prefers it to HOME on Linux.
	t.Setenv("XDG_CACHE_HOME", "")
}

func TestRunServesUntilEOF(t *testing.T) {
	// No "initialize" sent: an empty client stream should make Serve
	// return cleanly (EOF), and run should report exit code 0.
	isolateUserCache(t)
	var stdout, stderr bytes.Buffer
	code := run(nil, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
}

// deadlineExceededReader's Read always fails with os.ErrDeadlineExceeded,
// standing in for a real *os.File past its read deadline: since it is not a
// *os.File, pollableStdin passes it through unchanged, letting
// TestRun_DeadlineExceededExitsZero isolate run's own serveErr handling from
// pollableStdin's fd rewrapping (covered separately by
// TestPollableStdin_MakesInheritedBlockingPipeDeadlineCapable).
type deadlineExceededReader struct{}

func (deadlineExceededReader) Read([]byte) (int, error) {
	return 0, os.ErrDeadlineExceeded
}

// TestRun_DeadlineExceededExitsZero verifies run treats stdin's own
// SetReadDeadline-induced os.ErrDeadlineExceeded as a clean, intentional
// disconnect (exit code 0) rather than a real I/O error: this is exactly
// what a ClientGone callback triggers on stdin to unblock Serve's read loop
// when the LSP client process itself has died (see server.Options.ClientGone
// and internal/rpc.Server.Serve's read loop).
func TestRun_DeadlineExceededExitsZero(t *testing.T) {
	isolateUserCache(t)
	var stdout, stderr bytes.Buffer
	code := run(nil, deadlineExceededReader{}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
}

func TestRunIndexerRequiresEnv(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runIndexer(&stdout, &stderr)
	if code != 1 {
		t.Fatalf("runIndexer() with no env set: code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "GOLANCE_ROOT") {
		t.Fatalf("runIndexer() stderr = %q, want it to mention GOLANCE_ROOT", stderr.String())
	}
}

// TestApplyDefaultMemLimit_SetsLimitWhenUnset verifies that a GOMEMLIMIT-less
// environment gets defaultIndexerMemLimit — the case a production launch
// with neither --mem-limit nor GOLANCE_MEM_LIMIT configured hits, which
// otherwise leaves the indexer subprocess's heap unbounded (see
// defaultIndexerMemLimit's own doc for the measured peak-RSS cost of that).
func TestApplyDefaultMemLimit_SetsLimitWhenUnset(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(orig) })

	applyDefaultMemLimit(defaultIndexerMemLimit)

	if got := debug.SetMemoryLimit(-1); got != defaultIndexerMemLimit {
		t.Fatalf("SetMemoryLimit(-1) = %d, want %d", got, defaultIndexerMemLimit)
	}
}

// TestApplyDefaultMemLimit_ServerLimit verifies the SERVER path's own call
// (run, not runIndexer) applies defaultServerMemLimit — the backstop
// documented on that constant — via the identical, generalized
// applyDefaultMemLimit helper.
func TestApplyDefaultMemLimit_ServerLimit(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(orig) })

	applyDefaultMemLimit(defaultServerMemLimit)

	if got := debug.SetMemoryLimit(-1); got != defaultServerMemLimit {
		t.Fatalf("SetMemoryLimit(-1) = %d, want %d", got, defaultServerMemLimit)
	}
}

// TestApplyDefaultMemLimit_LeavesExistingLimitAlone verifies that a
// GOMEMLIMIT already present in the environment (set by internal/server
// forwarding --mem-limit/GOLANCE_MEM_LIMIT, or by a caller directly) is left
// untouched: applyDefaultMemLimit must never override a limit the runtime
// already applied from GOMEMLIMIT at process start.
func TestApplyDefaultMemLimit_LeavesExistingLimitAlone(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "8GiB")
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(orig) })

	const sentinel = 123456789
	debug.SetMemoryLimit(sentinel)

	applyDefaultMemLimit(defaultIndexerMemLimit)

	if got := debug.SetMemoryLimit(-1); got != sentinel {
		t.Fatalf("SetMemoryLimit(-1) = %d, want sentinel %d left unchanged", got, sentinel)
	}
}

// TestDeriveMemLimit verifies deriveMemLimit's floor and fraction behavior
// for both the indexer's and the server's fraction/floor pair, including the
// exact boundary where fraction*total equals floor.
func TestDeriveMemLimit(t *testing.T) {
	const GiB = int64(1 << 30)

	tests := []struct {
		name     string
		total    uint64
		ok       bool
		fraction float64
		floor    int64
		want     int64
	}{
		{
			name:     "unknown total falls back to floor",
			total:    48 << 30,
			ok:       false,
			fraction: indexerMemFraction,
			floor:    defaultIndexerMemLimit,
			want:     defaultIndexerMemLimit,
		},
		{
			name:     "16GB machine indexer stays at floor",
			total:    16 << 30,
			ok:       true,
			fraction: indexerMemFraction,
			floor:    defaultIndexerMemLimit,
			want:     4 * GiB,
		},
		{
			name:     "16GB machine server stays at floor",
			total:    16 << 30,
			ok:       true,
			fraction: serverMemFraction,
			floor:    defaultServerMemLimit,
			want:     8 * GiB,
		},
		{
			name:     "48GB machine indexer scales above floor",
			total:    48 << 30,
			ok:       true,
			fraction: indexerMemFraction,
			floor:    defaultIndexerMemLimit,
			want:     12 * GiB,
		},
		{
			name:     "48GB machine server scales above floor",
			total:    48 << 30,
			ok:       true,
			fraction: serverMemFraction,
			floor:    defaultServerMemLimit,
			want:     24 * GiB,
		},
		{
			name:     "8GB machine indexer undercuts floor",
			total:    8 << 30,
			ok:       true,
			fraction: indexerMemFraction,
			floor:    defaultIndexerMemLimit,
			want:     4 * GiB,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveMemLimit(tt.total, tt.ok, tt.fraction, tt.floor); got != tt.want {
				t.Errorf("deriveMemLimit(%d, %v, %v, %d) = %d, want %d", tt.total, tt.ok, tt.fraction, tt.floor, got, tt.want)
			}
		})
	}
}

// TestPhysicalMemory_Host verifies physicalMemory reports a plausible total
// on platforms with an OS-specific implementation, skipping on GOOS values
// that fall back to (0, false) (see memsize_other.go).
func TestPhysicalMemory_Host(t *testing.T) {
	total, ok := physicalMemory()
	if !ok {
		t.Skip("physicalMemory: not implemented on this GOOS")
	}
	const GiB = uint64(1 << 30)
	if total < GiB {
		t.Fatalf("physicalMemory() = %d, want > %d (1GiB)", total, GiB)
	}
}

// writeTinyModule writes a minimal single-package module to a fresh temp
// directory and returns its path.
func writeTinyModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/tiny\n\ngo 1.26\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tiny.go"), []byte("package tiny\n\n// V returns 1.\nfunc V() int { return 1 }\n"), 0o600); err != nil {
		t.Fatalf("write tiny.go: %v", err)
	}
	return dir
}

// TestLoadGraph_ReusesCacheWhenNotStale verifies that a second loadGraph
// call for the same root reuses the on-disk graph cache (graph.LoadCacheFor)
// instead of re-running `go list`, and that touching go.mod (making the
// cache stale per graph.Stale) forces a fresh load again.
func TestLoadGraph_ReusesCacheWhenNotStale(t *testing.T) {
	isolateUserCache(t)
	dir := writeTinyModule(t)
	opts := graph.Options{Dir: dir}
	patterns := []string{"./..."}
	var stderr bytes.Buffer

	snap1, fromCache1, err := loadGraph(opts, patterns, &stderr)
	if err != nil {
		t.Fatalf("loadGraph (first): %v", err)
	}
	if fromCache1 {
		t.Error("loadGraph (first) fromCache = true, want false (nothing cached yet)")
	}
	if len(snap1.Packages) == 0 {
		t.Fatal("loadGraph (first) returned an empty snapshot")
	}

	_, fromCache2, err := loadGraph(opts, patterns, &stderr)
	if err != nil {
		t.Fatalf("loadGraph (second): %v", err)
	}
	if !fromCache2 {
		t.Error("loadGraph (second) fromCache = false, want true (cache should be reused)")
	}

	// Touching go.mod must invalidate the cache (graph.Stale compares
	// mtimes, so the new mtime must be strictly later).
	goMod := filepath.Join(dir, "go.mod")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(goMod, future, future); err != nil {
		t.Fatalf("Chtimes(go.mod): %v", err)
	}

	_, fromCache3, err := loadGraph(opts, patterns, &stderr)
	if err != nil {
		t.Fatalf("loadGraph (after touching go.mod): %v", err)
	}
	if fromCache3 {
		t.Error("loadGraph (after touching go.mod) fromCache = true, want false (cache must be stale)")
	}
}

// TestRunIndexer_UsesLoadConfig checks that the indexer subprocess builds the
// facts index under the configuration the server passes it, so that it covers
// the files that configuration selects.
func TestRunIndexer_UsesLoadConfig(t *testing.T) {
	isolateUserCache(t)
	dir := writeTinyModule(t)
	tagged := filepath.Join(dir, "tagged")
	if err := os.MkdirAll(tagged, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tagged, "t.go"), []byte("//go:build e2e\n\npackage tagged\n\nfunc E2EOnly() {}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	encoded, err := server.EncodeLoadConfig(&graph.Options{BuildFlags: []string{"-tags=e2e"}})
	if err != nil {
		t.Fatalf("EncodeLoadConfig: %v", err)
	}

	for _, tt := range []struct {
		name    string
		config  string
		indexed bool
	}{
		{"default", "", false},
		{"with tags", encoded, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "index.db")
			t.Setenv(server.EnvRoot, dir)
			t.Setenv(server.EnvDB, dbPath)
			t.Setenv(server.EnvCAS, filepath.Join(t.TempDir(), "cas"))
			t.Setenv(server.EnvDepCAS, "")
			t.Setenv(server.EnvLoadConfig, tt.config)
			// index.Build reports progress concurrently: not into a buffer.
			var stderr bytes.Buffer
			if code := runIndexer(io.Discard, &stderr); code != 0 {
				t.Fatalf("runIndexer() = %d: %s", code, stderr.String())
			}
			db, err := store.Open(dbPath)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = db.Close() }()
			_, err = db.GetUnit(context.Background(), store.Hash("example.com/tiny/tagged"))
			if indexed := err == nil; indexed != tt.indexed {
				t.Errorf("tagged package indexed = %v (%v), want %v", indexed, err, tt.indexed)
			}
		})
	}
}

// The indexer hands the server what it finds wrong with each package as it
// goes, beside its progress.
func TestRunIndexer_Reports(t *testing.T) {
	isolateUserCache(t)
	dir := writeTinyModule(t)
	if err := os.WriteFile(filepath.Join(dir, "broken.go"), []byte("package tiny\n\nvar W int = \"a\"\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Setenv(server.EnvRoot, dir)
	t.Setenv(server.EnvDB, filepath.Join(t.TempDir(), "index.db"))
	t.Setenv(server.EnvCAS, filepath.Join(t.TempDir(), "cas"))
	t.Setenv(server.EnvDepCAS, "")
	t.Setenv(server.EnvLoadConfig, "")

	var stdout, stderr bytes.Buffer
	if code := runIndexer(&stdout, &stderr); code != 0 {
		t.Fatalf("runIndexer() = %d: %s", code, stderr.String())
	}
	for line := range strings.Lines(stdout.String()) {
		encoded, ok := strings.CutPrefix(line, "REPORT ")
		if !ok {
			continue
		}
		report, err := index.DecodeReport([]byte(encoded), dir, server.RelativeIndexPaths(dir))
		if err != nil {
			t.Fatalf("DecodeReport(%q): %v", encoded, err)
		}
		if report.PkgPath != "example.com/tiny" || len(report.Diagnostics) != 1 || !filepath.IsAbs(report.Diagnostics[0].File) {
			t.Errorf("report = %+v, want the one error of example.com/tiny", report)
		}
		return
	}
	t.Errorf("no report in the indexer's output %q", stdout.String())
}
