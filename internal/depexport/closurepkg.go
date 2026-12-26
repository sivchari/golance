package depexport

import (
	"context"
	"go/token"
	"go/types"
	"sync"

	"github.com/sivchari/golance/internal/typecheck"
)

// FileSet returns the set holding the positions of what Package returns.
func (cl *Closure) FileSet() *token.FileSet { return cl.set.fset }

// Decoded reports whether pkg is one of the set Package answers from.
func (cl *Closure) Decoded(pkg *types.Package) bool {
	return typecheck.NewImporter(cl.set.fset, nil, nil, cl.set.cache).Decoded(pkg)
}

// Rebased returns an importer over the closure's packages in which pkg stands
// for its path, as an external test sees the package it tests. What imports that
// path, directly or not, is decoded again from export data, against pkg; the
// rest are the packages Package returns.
func (cl *Closure) Rebased(pkg *types.Package) types.ImporterFrom {
	return typecheck.NewImporter(cl.set.fset, nil, closureExports{cl}, cl.set.cache).With(pkg)
}

// closureExports is the export data of a closure's packages.
type closureExports struct{ cl *Closure }

// ExportData implements typecheck.ExportSource, building pkgPath's closure if
// it has not been started. ok is false for a package that is not known.
func (e closureExports) ExportData(pkgPath string) (data []byte, ok bool, err error) {
	t := e.cl.schedule(pkgPath)
	if t == nil {
		return nil, false, nil
	}
	select {
	case <-t.ready:
	case <-e.cl.ctx.Done():
		return nil, false, e.cl.ctx.Err()
	}
	data, err = e.cl.c.data(e.cl.ctx, t)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// Load checks pkgPaths and what they import, all at once, for a caller about to
// take each with Package. It returns early once ctx is done.
func (cl *Closure) Load(ctx context.Context, pkgPaths []string) {
	var wg sync.WaitGroup
	for _, t := range cl.scheduleAll(pkgPaths) {
		wg.Go(func() {
			select {
			case <-t.ready:
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
}

// Package returns pkgPath as the closure holds it, checking its closure if that
// has not been started. ok is false for a package that is not known.
//
// Every package it returns, and everything those refer to, is of one set, so
// that each path has one identity among them. A dependency checked without a
// fault is the package that was checked, declarations only; one with a fault, or
// one the closure found persisted, is decoded from its export data.
//
// All of them are complete, and so may be read while the closure goes on
// working: a decode writes into the packages that the one decoded refers to and
// that are not filled in yet, which no caller can then have.
func (cl *Closure) Package(pkgPath string) (pkg *types.Package, ok bool, err error) {
	if err := cl.ctx.Err(); err != nil {
		return nil, false, err
	}
	t := cl.schedule(pkgPath)
	if t == nil {
		return nil, false, nil
	}
	if err := cl.fill(t.n); err != nil {
		return nil, false, err
	}
	pkg, ok = cl.set.cache.Lookup(t.n.pkgPath)
	return pkg, ok, nil
}

// fill brings n's package into the set, after everything it imports, once.
func (cl *Closure) fill(n *node) error {
	cl.mu.Lock()
	filled, ok := cl.filled[n]
	if !ok {
		// Imports form no cycle, so one waiting for another's cannot hang.
		filled = sync.OnceValue(func() error { return cl.decode(n) })
		cl.filled[n] = filled
	}
	cl.mu.Unlock()
	return filled()
}

// decode is fill's work: with all n imports filled in, decoding n writes into
// no package but its own.
func (cl *Closure) decode(n *node) error {
	for _, dep := range n.deps {
		if err := cl.fill(dep); err != nil {
			return err
		}
	}
	cl.mu.Lock()
	t := cl.b.schedule(cl.ctx, n)
	cl.mu.Unlock()
	select {
	case <-t.ready:
	case <-cl.ctx.Done():
		return cl.ctx.Err()
	}
	if t.res.err != nil {
		return t.res.err
	}
	if _, ok := cl.set.cache.Lookup(n.pkgPath); ok {
		return nil
	}
	data, err := cl.c.data(cl.ctx, t)
	if err != nil {
		return err
	}
	_, err = typecheck.ReadExport(data, cl.set.fset, n.pkgPath, cl.set.cache)
	return err
}
