package server

import (
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// TestShouldDiscardDepCache covers shouldDiscardDepCache's own decision
// table: only a full rebuild (rebuild=true) that actually installed a fresh
// index (idx != nil) and was not about to be retried against a locked path
// (locked=true) should discard the workspace's depCache. See
// shouldDiscardDepCache's own doc for why each other combination is a
// no-op.
func TestShouldDiscardDepCache(t *testing.T) {
	someIdx := &indexState{}
	tests := []struct {
		name    string
		rebuild bool
		locked  bool
		idx     *indexState
		want    bool
	}{
		{"full rebuild installed a fresh index", true, false, someIdx, true},
		{"cold start (not a rebuild) installed a fresh index", false, false, someIdx, false},
		{"full rebuild found the path locked, retry pending", true, true, nil, false},
		{"full rebuild left the index unavailable", true, false, nil, false},
		{"cold start found the path locked, retry pending", false, true, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldDiscardDepCache(tt.rebuild, tt.locked, tt.idx); got != tt.want {
				t.Errorf("shouldDiscardDepCache(%v, %v, idx=%v) = %v, want %v", tt.rebuild, tt.locked, tt.idx != nil, got, tt.want)
			}
		})
	}
}

// TestServer_DiscardStaleDepCache verifies discardStaleDepCache's own two
// cases: it resets the current workspace's depCache when one is installed,
// and is a silent no-op when s.workspace() is nil (Stop raced it, or the
// session never got past its initial graph load). The reset is in place, as
// the engine's importer holds the same holder, and replaces the FileSet along
// with the packages.
func TestServer_DiscardStaleDepCache(t *testing.T) {
	t.Run("resets the installed workspace's depCache", func(t *testing.T) {
		s, _ := newTestServerNoIndex(t)
		ws := s.workspace()
		if _, err := ws.depCache.decodeExport("example.com/bogus", []byte("garbage")); err == nil {
			t.Fatal("decodeExport(garbage) succeeded unexpectedly")
		}
		if ws.depCache.cache.FailedLen() != 1 {
			t.Fatalf("cache.FailedLen() = %d before discardStaleDepCache, want 1", ws.depCache.cache.FailedLen())
		}

		fset := ws.depCache.fset

		s.discardStaleDepCache()

		if ws.depCache.fset == fset {
			t.Error("discardStaleDepCache() left the old *token.FileSet in place, want a fresh one")
		}
		if ws.depCache.cache.FailedLen() != 0 {
			t.Errorf("cache.FailedLen() after discardStaleDepCache() = %d, want 0", ws.depCache.cache.FailedLen())
		}
	})

	t.Run("no-op when no workspace is installed", func(*testing.T) {
		s := &Server{}
		s.discardStaleDepCache() // must not panic
	})
}

// decodeExport decodes data, pkgPath's export data, into d's current pair.
func (d *depCacheHolder) decodeExport(pkgPath string, data []byte) (*types.Package, error) {
	target := d.decodeTarget()
	return typecheck.ReadExport(data, target.fset, pkgPath, target.cache)
}
