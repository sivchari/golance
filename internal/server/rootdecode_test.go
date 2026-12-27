package server

import (
	"context"
	"errors"
	"go/types"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/check"
)

const rootDecodePkg = "example.com/rootexport/b"

// newRootDecodeFixture returns an engineImporter over a private copy of
// testdata/rootexport with a built facts index, plus a function removing the
// index's blobs, after which only an already-decoded package can resolve.
func newRootDecodeFixture(t *testing.T) (s *Server, ei *engineImporter, root string, dropBlobs func()) {
	t.Helper()
	root = t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", "rootexport"))); err != nil {
		t.Fatalf("copy testdata: %v", err)
	}
	s, casDir := newRootExportTestServerAt(t, root)
	ws := s.workspace()
	ei = &engineImporter{
		unsaved:    s.unsaved,
		depCache:   ws.depCache,
		graphSrc:   ws.graphSrc,
		rootExport: newRootExportSource(ws.graphSrc, s.overlay, func() *indexState { return s.idx.Load() }, RelativeIndexPaths(root)),
	}
	return s, ei, root, func() {
		if err := os.RemoveAll(casDir); err != nil {
			t.Fatalf("remove CAS: %v", err)
		}
	}
}

// decodeNow resolves rootDecodePkg the way a check starting now would.
func decodeNow(ei *engineImporter) (*types.Package, bool) {
	return ei.decodeRoot(context.Background(), rootDecodePkg, ei.depCache.decodeTarget())
}

// TestEngineImporter_DecodeRoot_ReusesUnchangedPackage asserts that an
// unchanged root package is not validated against the index a second time.
func TestEngineImporter_DecodeRoot_ReusesUnchangedPackage(t *testing.T) {
	_, ei, _, dropBlobs := newRootDecodeFixture(t)
	first, ok := decodeNow(ei)
	if !ok {
		t.Fatal("first decodeRoot failed")
	}
	dropBlobs()
	second, ok := decodeNow(ei)
	if !ok || second != first {
		t.Fatalf("second decodeRoot = %v, %v; want the first call's package", second, ok)
	}
}

// TestEngineImporter_DecodeRoot_Revalidates asserts that every change that
// can make a decoded root package stale sends the next call back to the
// index.
func TestEngineImporter_DecodeRoot_Revalidates(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, s *Server, root string)
	}{
		{"decode cache invalidated", func(_ *testing.T, s *Server, _ string) {
			s.workspace().depCache.invalidate([]string{rootDecodePkg})
		}},
		{"file modified on disk", func(t *testing.T, _ *Server, root string) {
			when := time.Now().Add(time.Hour)
			if err := os.Chtimes(filepath.Join(root, "b", "b.go"), when, when); err != nil {
				t.Fatalf("chtimes: %v", err)
			}
		}},
		{"file added", func(t *testing.T, _ *Server, root string) {
			if err := os.WriteFile(filepath.Join(root, "b", "more.go"), []byte("package b\n"), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
		}},
		{"unsaved edit", func(t *testing.T, s *Server, root string) {
			openDoc(t, s, filepath.Join(root, "b", "b.go"), "package b\n\nfunc Value() int { return 1 }\n")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, ei, root, dropBlobs := newRootDecodeFixture(t)
			if _, ok := decodeNow(ei); !ok {
				t.Fatal("first decodeRoot failed")
			}
			dropBlobs()
			tt.change(t, s, root)
			if _, ok := decodeNow(ei); ok {
				t.Error("decodeRoot reused a package the change made stale")
			}
		})
	}
}

// countingImporter counts the imports that reach it and resolves none.
type countingImporter struct{ calls int }

func (c *countingImporter) Import(path string) (*types.Package, error) {
	return c.ImportFrom(path, "", 0)
}

func (c *countingImporter) ImportFrom(string, string, types.ImportMode) (*types.Package, error) {
	c.calls++
	return nil, errors.New("unresolved")
}

// rootGetterFunc returns a getRoot that fails the way GetPackage does when
// the recheck is canceled while it waits.
func rootGetterFunc(cancel context.CancelFunc) func(context.Context, string) (*check.CheckedPackage, error) {
	return func(ctx context.Context, _ string) (*check.CheckedPackage, error) {
		cancel()
		return nil, ctx.Err()
	}
}

// TestRootAwareImporter_CanceledDoesNotFallBack asserts that a canceled
// recheck does not go on to resolve a root package from source.
func TestRootAwareImporter_CanceledDoesNotFallBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	base := &countingImporter{}
	imp := rootAwareImporter{
		ctx:        ctx,
		base:       base,
		isRoot:     func(string) bool { return true },
		decodeRoot: func(context.Context, string) (*types.Package, bool) { return nil, false },
		getRoot:    rootGetterFunc(cancel),
	}
	if _, err := imp.Import("example.com/x"); !errors.Is(err, context.Canceled) {
		t.Errorf("Import error = %v, want context.Canceled", err)
	}
	if base.calls != 0 {
		t.Errorf("base importer called %d times after cancellation, want 0", base.calls)
	}
}

// TestEngineImporter_Importer_DecodesIntoItsOwnCache asserts that a root
// import decodes into the same cache as the dependency imports of the same
// check, even if the cache is replaced while that check runs: two caches
// hold two identities of every shared type, and go/types then reports type
// errors that do not exist.
func TestEngineImporter_Importer_DecodesIntoItsOwnCache(t *testing.T) {
	s, ei, _, _ := newRootDecodeFixture(t)
	ws := s.workspace()
	ei.fallback = ws.rootFallback
	imp := ei.importer(context.Background())

	ws.depCache.invalidate([]string{"example.com/unrelated"})
	replaced := ws.depCache.decodeTarget().cache

	if _, err := imp.Import(rootDecodePkg); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if got := replaced.Len(); got != 0 {
		t.Errorf("%d packages decoded into the cache that replaced the check's own, want 0", got)
	}
}

// TestEngineImporter_DecodeRoot_DropsEntriesOfEarlierCaches asserts that a
// memo entry that can no longer be reused does not keep the decode cache it
// belongs to alive.
func TestEngineImporter_DecodeRoot_DropsEntriesOfEarlierCaches(t *testing.T) {
	s, ei, _, _ := newRootDecodeFixture(t)
	if _, ok := decodeNow(ei); !ok {
		t.Fatal("first decodeRoot failed")
	}
	s.workspace().depCache.invalidate([]string{rootDecodePkg})
	if _, ok := ei.decodeRoot(context.Background(), "example.com/rootexport/c", ei.depCache.decodeTarget()); !ok {
		t.Fatal("decodeRoot of c failed")
	}

	current := ei.depCache.decodeTarget().cache
	for pkgPath, memo := range ei.decoded {
		if memo.cache != current {
			t.Errorf("memo of %s still holds an earlier decode cache", pkgPath)
		}
	}
}
