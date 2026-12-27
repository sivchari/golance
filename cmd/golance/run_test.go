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
	"testing/iotest"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/server"
	"github.com/sivchari/golance/internal/store"
)

func TestRun_Arguments(t *testing.T) {
	tests := []struct {
		arg    string
		code   int
		stdout string
	}{
		{arg: "-version", code: 0, stdout: "golance"},
		{arg: "-does-not-exist", code: 2},
		{arg: "bogus-positional-arg", code: 2},
	}
	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run([]string{tt.arg}, strings.NewReader(""), &stdout, &stderr)
			if code != tt.code || !strings.Contains(stdout.String(), tt.stdout) {
				t.Errorf("run(%s) = %d with stdout %q, want %d mentioning %q (stderr: %s)", tt.arg, code, stdout.String(), tt.code, tt.stdout, stderr.String())
			}
		})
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

// TestRun_EndOfInputExitsZero asserts that both ways a session's input ends
// are clean exits: EOF, and the read deadline server.Options.ClientGone sets
// on stdin once the client process has died.
func TestRun_EndOfInputExitsZero(t *testing.T) {
	for name, stdin := range map[string]io.Reader{
		"eof":           strings.NewReader(""),
		"read deadline": iotest.ErrReader(os.ErrDeadlineExceeded),
	} {
		t.Run(name, func(t *testing.T) {
			isolateUserCache(t)
			var stdout, stderr bytes.Buffer
			if code := run(nil, stdin, &stdout, &stderr); code != 0 {
				t.Fatalf("run() code = %d, want 0 (stderr: %s)", code, stderr.String())
			}
		})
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

// TestApplyDefaultMemLimit asserts that the default applies only when
// GOMEMLIMIT is unset: a limit the runtime already took from it, such as one
// forwarded from --mem-limit, is never overridden.
func TestApplyDefaultMemLimit(t *testing.T) {
	const current = 123456789
	tests := []struct {
		name       string
		gomemlimit string
		want       int64
	}{
		{name: "unset", want: defaultIndexerMemLimit},
		{name: "set", gomemlimit: "8GiB", want: current},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOMEMLIMIT", tt.gomemlimit)
			orig := debug.SetMemoryLimit(current)
			t.Cleanup(func() { debug.SetMemoryLimit(orig) })

			applyDefaultMemLimit(defaultIndexerMemLimit)

			if got := debug.SetMemoryLimit(-1); got != tt.want {
				t.Errorf("SetMemoryLimit(-1) = %d, want %d", got, tt.want)
			}
		})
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
