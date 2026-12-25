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

// The walk reads the Imports of placeholders, which a decode running beside it
// writes. The race detector is what fails this test.
func TestImporter_DuplicateImportPath_BesideADecode(t *testing.T) {
	const leaf, user = "example.com/leaf", "example.com/user"
	fset := token.NewFileSet()
	leafPkg := types.NewPackage(leaf, "leaf")
	named := types.NewNamed(types.NewTypeName(token.NoPos, leafPkg, "A", nil), types.Typ[types.Int], nil)
	leafPkg.Scope().Insert(named.Obj())
	leafPkg.MarkComplete()
	userPkg := types.NewPackage(user, "user")
	userPkg.Scope().Insert(types.NewVar(token.NoPos, userPkg, "V", named))
	userPkg.SetImports([]*types.Package{leafPkg})
	userPkg.MarkComplete()

	blobs := map[string][]byte{}
	for _, pkg := range []*types.Package{leafPkg, userPkg} {
		blob, err := typecheck.WriteExport(pkg, fset)
		if err != nil {
			t.Fatalf("WriteExport %s: %v", pkg.Path(), err)
		}
		blobs[pkg.Path()] = blob
	}

	for range 20 {
		imp := typecheck.NewImporter(token.NewFileSet(), blobSource{blobs: blobs}, nil, typecheck.NewCache())
		// leaf is now a placeholder among user's imports.
		decoded, err := imp.Import(user)
		if err != nil {
			t.Fatalf("Import %s: %v", user, err)
		}

		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := imp.Import(leaf); err != nil {
				t.Errorf("Import %s: %v", leaf, err)
			}
		})
		wg.Go(func() {
			if dup := imp.DuplicateImportPath(decoded); dup != "" {
				t.Errorf("DuplicateImportPath = %q, want none", dup)
			}
		})
		wg.Wait()
	}
}
