package server

import (
	"context"
	"go/types"

	"github.com/sivchari/golance/internal/typecheck"
)

var _ typecheck.Rebaser = (*rootAwareImporter)(nil)

// With implements [typecheck.Rebaser]. Root packages are decoded again,
// against pkg, rather than into the shared decode cache.
func (r *rootAwareImporter) With(pkg *types.Package) types.ImporterFrom {
	rebaser, ok := r.base.(typecheck.Rebaser)
	if !ok {
		return r
	}
	base, ok := rebaser.With(pkg).(*typecheck.Importer)
	if !ok {
		return r
	}
	isRoot := r.isRoot
	out := *r
	out.base = base
	out.isRoot = func(path string) bool { return path != pkg.Path() && isRoot(path) }
	out.decodeRoot = func(ctx context.Context, path string) (*types.Package, bool) {
		data, ok := r.rootBlob(ctx, path)
		if !ok {
			return nil, false
		}
		decoded, err := base.Read(data, path)
		return decoded, err == nil
	}
	return &out
}
