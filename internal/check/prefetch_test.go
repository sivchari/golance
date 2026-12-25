package check

import (
	"context"
	"go/types"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/overlay"
)

// prefetchRecorder wraps a recheck's importer, recording what Prefetch was
// asked for and whether any import preceded it.
type prefetchRecorder struct {
	types.ImporterFrom
	prefetched    *[]string
	importedFirst *bool
}

func (r prefetchRecorder) Prefetch(_ context.Context, paths []string) {
	*r.prefetched = append(*r.prefetched, paths...)
}

func (r prefetchRecorder) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if len(*r.prefetched) == 0 {
		*r.importedFirst = true
	}
	return r.ImporterFrom.ImportFrom(path, dir, mode)
}

func TestGet_PrefetchesEveryImportBeforeTypeChecking(t *testing.T) {
	var prefetched []string
	var importedFirst bool
	e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{}, func(inner Importer) Importer {
		return func(ctx context.Context) types.ImporterFrom {
			return prefetchRecorder{ImporterFrom: inner(ctx), prefetched: &prefetched, importedFirst: &importedFirst}
		}
	})

	cp, err := e.Get(context.Background(), filepath.Join(root, "depuser", "depuser.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if importedFirst {
		t.Error("an import was resolved before Prefetch was called")
	}
	var want []string
	for _, imp := range cp.Package().Imports() {
		want = append(want, imp.Path())
	}
	if len(want) == 0 {
		t.Fatal("fixture package imports nothing")
	}
	slices.Sort(want)
	slices.Sort(prefetched)
	if !slices.Equal(prefetched, want) {
		t.Errorf("prefetched = %v, want %v", prefetched, want)
	}
}
