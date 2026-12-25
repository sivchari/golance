package check

import (
	"context"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_Get_OpenDocumentsKeepTheirPackages asserts that a package the
// editor has a document of is not evicted to make room for another, up to
// OpenLimits.Packages packages and OpenLimits.Bytes of source: switching between
// open files must not check their packages again.
func TestEngine_Get_OpenDocumentsKeepTheirPackages(t *testing.T) {
	tests := []struct {
		name     string
		maxOpen  int
		maxBytes int
		want     int64
	}{
		{name: "both kept", maxOpen: 2, want: 2},
		{name: "more open packages than OpenLimits.Packages", maxOpen: 1, want: 3},
		{name: "more open source than OpenLimits.Bytes", maxOpen: 2, maxBytes: 1, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var checks int64
			hook := func(imp Importer) Importer {
				return func(ctx context.Context) types.ImporterFrom {
					atomic.AddInt64(&checks, 1)
					return imp(ctx)
				}
			}
			ov := overlay.New()
			e, root := newTestEngineWithImporterHook(t, ov, Options{MaxLRU: 1, Open: &OpenLimits{Packages: tt.maxOpen, Bytes: tt.maxBytes}}, hook)
			first := filepath.Join(root, "basic", "basic.go")
			second := filepath.Join(root, "lru", "pkg1", "pkg1.go")
			for _, path := range []string{first, second} {
				text, err := os.ReadFile(filepath.Clean(path))
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: string(text)}})
			}

			for _, path := range []string{first, second, first} {
				if _, err := e.Get(context.Background(), path); err != nil {
					t.Fatalf("Get(%s): %v", path, err)
				}
			}

			if got := atomic.LoadInt64(&checks); got != tt.want {
				t.Errorf("checks = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestEngine_EvictLocked_ClosedPackagesGoFirst asserts that open and closed
// packages share OpenLimits.Bytes, and that a closed one is dropped before an
// open one, whenever either was last used.
func TestEngine_EvictLocked_ClosedPackagesGoFirst(t *testing.T) {
	const size = 100
	tests := []struct {
		name     string
		maxBytes int
		want     []string
	}{
		{name: "all fit", maxBytes: 4 * size, want: []string{"added", "closed", "openNew", "openOld"}},
		{name: "the closed one goes", maxBytes: 3 * size, want: []string{"added", "openNew", "openOld"}},
		{name: "then the oldest open one", maxBytes: 2 * size, want: []string{"added", "openNew"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ov := overlay.New()
			e, _ := newTestEngineWithImporterHook(t, ov, Options{Open: &OpenLimits{Bytes: tt.maxBytes}}, func(imp Importer) Importer { return imp })
			dir := t.TempDir()
			e.mu.Lock()
			defer e.mu.Unlock()
			// Listed from the least recently used.
			for i, name := range []string{"openOld", "openNew", "closed", "added"} {
				path := filepath.Join(dir, name+".go")
				if strings.HasPrefix(name, "open") {
					ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(path)}})
				}
				e.cache[unitKey{dir: name}] = &cacheEntry{
					pkg:      &CheckedPackage{texts: map[string][]byte{path: make([]byte, size)}},
					lastUsed: time.Unix(int64(i), 0),
				}
			}

			e.evictLocked(unitKey{dir: "added"})

			var got []string
			for key := range e.cache {
				got = append(got, key.dir)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("cached = %v, want %v", got, tt.want)
			}
		})
	}
}
