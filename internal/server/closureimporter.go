package server

import (
	"context"
	"fmt"
	"go/token"
	"go/types"

	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/typecheck"
)

var _ typecheck.Rebaser = (*closureImporter)(nil)

// closureImporter resolves imports, the workspace's packages among them, to the
// packages a closure holds, as they are: nothing is written as export data or
// decoded again for the check that takes them. It serves one check, which takes
// everything from the one closure, so that each path has one identity in it.
type closureImporter struct {
	closure *depexport.Closure
	partial bool
}

// Import implements types.Importer.
func (c *closureImporter) Import(path string) (*types.Package, error) {
	return c.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom. An import the closure fails to
// produce is left to the index, as the gate leaves one.
func (c *closureImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	if path == types.Unsafe.Path() {
		return types.Unsafe, nil
	}
	pkg, ok, err := c.closure.Package(path)
	if err != nil {
		c.partial = true
		return nil, fmt.Errorf("%w: %s: %w", errColdGate, path, err)
	}
	if !ok {
		// The words typecheck.Importer uses, so that the diagnostic reads the
		// same before and after the index.
		return nil, fmt.Errorf("typecheck: no export data for %s", path)
	}
	return pkg, nil
}

// With implements [typecheck.Rebaser], for the check of an external test.
func (c *closureImporter) With(pkg *types.Package) types.ImporterFrom {
	return c.closure.Rebased(pkg)
}

// Retained returns importers over c's closure, which stays usable after the
// server has dropped it. Each call returns a new one, so that a failed import
// is recorded by no other user.
func (c *closureImporter) Retained() func() types.ImporterFrom {
	closure := c.closure
	return func() types.ImporterFrom { return &closureImporter{closure: closure} }
}

// FileSet returns the set holding the positions of what c returns.
func (c *closureImporter) FileSet() *token.FileSet { return c.closure.FileSet() }

// Decoded reports whether pkg is one of the closure's.
func (c *closureImporter) Decoded(pkg *types.Package) bool { return c.closure.Decoded(pkg) }

// Partial reports whether an import was left unresolved for now.
func (c *closureImporter) Partial() bool { return c.partial }

// Prefetch checks paths' closures at once: a check asks for its imports one at
// a time, and each alone would use few of the processors. It returns early once
// ctx is done.
func (c *closureImporter) Prefetch(ctx context.Context, paths []string) {
	c.closure.Load(ctx, paths)
}

// prefetchesRoots reports that Prefetch is of use for the workspace's own
// packages too.
func (c *closureImporter) prefetchesRoots() bool { return true }
