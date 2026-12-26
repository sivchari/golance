package server

import (
	"context"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depexport"
)

// The index may become ready while a check gets its importer. A check that
// takes the closure's packages takes nothing decoded beside them, which would
// give a package two identities in it.
func TestEngineImporter_IndexReadyAfterTheClosureWasTaken(t *testing.T) {
	asked := 0
	depCache := newDepCacheHolder(nil, nil, nil, func() bool {
		asked++
		return asked > 1
	})
	depCache.cold = &coldImports{building: func() bool { return true }, closure: &depexport.Closure{}}
	ei := &engineImporter{
		depCache:   depCache,
		graphSrc:   &check.GraphSource{},
		rootExport: &rootExportSource{idx: func() *indexState { return nil }},
		fallback:   &check.Engine{},
	}

	imp := ei.importer(context.Background())
	if _, ok := imp.(*closureImporter); !ok {
		t.Errorf("importer = %T, want the closure's alone", imp)
	}
}
