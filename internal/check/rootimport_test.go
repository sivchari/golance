package check

import (
	"context"
	"go/types"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/sivchari/golance/internal/overlay"
)

// recursiveRootImporter wraps a base Importer with an ImportFrom that
// resolves target by recursively calling back into the very Engine it is
// serving (via engine.GetPackage) instead of falling through to base — the
// same shape internal/server's rootAwareImporter uses in production to
// route a ROOT-package import through Engine's own cache. engine is set
// once, after newTestEngineWithImporterHook returns the Engine this
// importer feeds (a two-phase construction unavoidable here, mirroring
// internal/server's own: the hook must exist before New returns an Engine
// to recurse into).
type recursiveRootImporter struct {
	base   Importer
	engine *Engine
	target string
	calls  *int64
}

func (r *recursiveRootImporter) importer(ctx context.Context) types.ImporterFrom {
	return recursiveRootImporterFrom{ctx: ctx, base: r.base(ctx), engine: r.engine, target: r.target, calls: r.calls}
}

type recursiveRootImporterFrom struct {
	ctx    context.Context
	base   types.ImporterFrom
	engine *Engine
	target string
	calls  *int64
}

func (r recursiveRootImporterFrom) Import(path string) (*types.Package, error) {
	return r.ImportFrom(path, "", 0)
}

func (r recursiveRootImporterFrom) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if path == r.target {
		atomic.AddInt64(r.calls, 1)
		cp, err := r.engine.GetPackage(r.ctx, path)
		if err != nil {
			return nil, err
		}
		return cp.Package(), nil
	}
	return r.base.ImportFrom(path, dir, mode)
}

// TestEngine_Get_RecursiveGetPackageResolvesRootImport covers GetPackage's
// intended use: an Importer that, while running INSIDE runRecheck for one
// unit (rootuser), recursively calls back into the same Engine via
// GetPackage to resolve a different unit (basic) that unit imports. Before
// GetPackage existed, a caller in this position had no way to resolve a
// root-to-root import through Engine's own cache at all — every prior
// caller of e.newImporter always resolved dependencies through a separate,
// non-recursive path (typecheck.Importer/depexport.Cache). This pins two
// things at once: the recursive call does not deadlock (Get/GetPackage
// never hold e.mu across their own blocking wait — see getUnit), and the
// *types.Package it returns is pointer-identical to what a direct Get for
// the same package produces, proving both routes share the same cache
// entry.
func TestEngine_Get_RecursiveGetPackageResolvesRootImport(t *testing.T) {
	var basicResolveCalls int64
	ri := &recursiveRootImporter{target: "example.com/checkmod/basic", calls: &basicResolveCalls}
	e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{}, func(imp Importer) Importer {
		ri.base = imp
		return ri.importer
	})
	ri.engine = e

	ctx := context.Background()
	rootuserFile := filepath.Join(root, "rootuser", "rootuser.go")
	cp, err := e.Get(ctx, rootuserFile)
	if err != nil {
		t.Fatalf("Get(rootuser): %v", err)
	}
	if got := atomic.LoadInt64(&basicResolveCalls); got != 1 {
		t.Errorf("recursive ImportFrom(basic) called %d times, want exactly 1", got)
	}

	basicFile := filepath.Join(root, "basic", "basic.go")
	basicCP, err := e.Get(ctx, basicFile)
	if err != nil {
		t.Fatalf("Get(basic): %v", err)
	}

	var basicImport *types.Package
	for _, imp := range cp.Package().Imports() {
		if imp.Path() == "example.com/checkmod/basic" {
			basicImport = imp
		}
	}
	if basicImport == nil {
		t.Fatal("rootuser's checked package has no basic import recorded")
	}
	if basicImport != basicCP.Package() {
		t.Error("recursive GetPackage resolved a *types.Package instance different from a direct Get for the same package — identity broken")
	}
	if got := basicImport.Scope().Lookup("Add"); got == nil {
		t.Error("resolved basic package's scope has no Add declaration")
	}
}
