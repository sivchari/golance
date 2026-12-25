package typecheck_test

import (
	"go/token"
	"go/types"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// meetingSource answers no request before parties of them are waiting.
type meetingSource struct {
	blob    []byte
	arrived *sync.WaitGroup
}

func (s meetingSource) ExportData(string) ([]byte, bool, error) {
	s.arrived.Done()
	s.arrived.Wait()
	return s.blob, true, nil
}

// Importers sharing a Cache each have their own singleflight, and a decode
// mutates the package other goroutines may already be type-checking against.
func TestImportFrom_ImportersSharingACacheDecodeAPathOnce(t *testing.T) {
	const path = "example.com/shared"
	pkg := types.NewPackage(path, "shared")
	pkg.MarkComplete()
	blob, err := typecheck.WriteExport(pkg, token.NewFileSet())
	if err != nil {
		t.Fatalf("WriteExport: %v", err)
	}

	const importers = 2
	var arrived sync.WaitGroup
	arrived.Add(importers)
	fset := token.NewFileSet()
	cache := typecheck.NewCache()

	var wg sync.WaitGroup
	for range importers {
		imp := typecheck.NewImporter(fset, nil, meetingSource{blob: blob, arrived: &arrived}, cache)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := imp.Import(path); err != nil {
				t.Errorf("Import: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := cache.Decodes(); got != 1 {
		t.Errorf("Decodes() = %d, want 1", got)
	}
}
