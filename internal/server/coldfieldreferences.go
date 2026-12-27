package server

// This file answers references to a struct field while the index is being
// built. A package selects an exported field of any type it gets hold of, so
// every package reaching the declaring one through its imports can name it.
//
// A field is identified by the path naming it in its package, as the index
// identifies it, looked up in that package as its source now is. Positions do
// not identify it: a check still held of an importing package keeps the lines
// the declaring one had when it was imported.

import (
	"context"
	"go/ast"
	"go/types"
	"runtime"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/types/objectpath"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/typecheck"
	"github.com/sivchari/golance/internal/xref"
)

// fieldRef is a mention of a field, by the path naming it in its package.
type fieldRef struct {
	path objectpath.Path
	loc  xref.Location
}

// fieldMentions is what checked packages say of the fields of one name of one
// package.
type fieldMentions struct {
	pkgPath, name string
	// pkg is the declaring package as checked from its source.
	pkg         *types.Package
	decls, uses []fieldRef
}

// isField reports whether obj is a struct field of a package.
func isField(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && v.IsField() && v.Pkg() != nil
}

// fieldPath returns the path naming field, an object of cp's check, in the
// package declaring it.
func fieldPath(cp *check.CheckedPackage, field *types.Var) (objectpath.Path, error) {
	return typecheck.ObjectPath(cp.Declared(field.Origin()))
}

// coldFieldReferences answers references to field, as cp has it, while the
// index is being built. ok is false for an embedded field, one that no path
// names, as that of a local struct, and whenever a mention might be missing or
// cannot be attributed.
func (s *Server) coldFieldReferences(ctx context.Context, ws *workspace, cp *check.CheckedPackage, field *types.Var, includeDecl bool) ([]xref.Location, bool) {
	// An embedded field is named together with its type.
	if field.Embedded() {
		return nil, false
	}
	target, err := fieldPath(cp, field)
	if err != nil {
		return nil, false
	}
	m := &fieldMentions{pkgPath: field.Pkg().Path(), name: field.Name()}
	paths := []string{m.pkgPath}
	if field.Exported() {
		paths = ws.snap.ClosureUnits(m.pkgPath)
	}
	files, ok := s.filesNamingAmong(ws, paths, m.name)
	if !ok {
		return nil, false
	}
	var mu sync.Mutex
	seen := make(map[*check.CheckedPackage]bool)
	var g errgroup.Group
	g.SetLimit(runtime.GOMAXPROCS(0))
	for _, file := range files {
		g.Go(func() error {
			unit, err := ws.rootFallback.Get(ctx, file)
			if err != nil {
				return err
			}
			// An error can leave a selection, and so a use, unresolved.
			if unit.Partial() || !unit.Sound() {
				return errColdGate
			}
			mu.Lock()
			defer mu.Unlock()
			if seen[unit] {
				return nil
			}
			seen[unit] = true
			if !m.add(unit) {
				return errColdGate
			}
			return nil
		})
	}
	if g.Wait() != nil {
		return nil, false
	}
	return m.references(target, includeDecl)
}

// add records what cp says of m's fields, or reports false if it has a mention
// that cannot be attributed or placed.
func (m *fieldMentions) add(cp *check.CheckedPackage) bool {
	if cp.Package().Path() == m.pkgPath {
		m.pkg = cp.Package()
	}
	for id, obj := range cp.Info().Uses {
		if !m.record(cp, id, obj, &m.uses) {
			return false
		}
	}
	for id, obj := range cp.Info().Defs {
		if !m.record(cp, id, obj, &m.decls) {
			return false
		}
	}
	return true
}

// record appends to refs the mention id makes of obj, if that is one of m's
// fields.
func (m *fieldMentions) record(cp *check.CheckedPackage, id *ast.Ident, obj types.Object, refs *[]fieldRef) bool {
	v, ok := obj.(*types.Var)
	if !ok || !isField(v) || v.Name() != m.name || v.Pkg().Path() != m.pkgPath {
		return true
	}
	path, err := fieldPath(cp, v)
	if err != nil {
		// A field of the package's own check that no path names is not the
		// one asked about. An imported one may be.
		return v.Pkg() == cp.Package()
	}
	loc, ok := xrefLocation(cp, id)
	*refs = append(*refs, fieldRef{path, loc})
	return ok
}

// lookup returns the field of m's name that path names in the declaring
// package.
func (m *fieldMentions) lookup(path objectpath.Path) (*types.Var, bool) {
	if m.pkg == nil {
		return nil, false
	}
	var obj types.Object
	var err error
	typecheck.ReadScopes(func() { obj, err = objectpath.Object(m.pkg, path) })
	v, ok := obj.(*types.Var)
	return v, err == nil && ok && v.IsField() && v.Name() == m.name
}

// references returns the mentions of the field target names. ok is false if
// its declaration was not found, or a mention names no field of m's: the check
// it was found in knows the declaring package as it no longer is.
func (m *fieldMentions) references(target objectpath.Path, includeDecl bool) ([]xref.Location, bool) {
	field, ok := m.lookup(target)
	if !ok {
		return nil, false
	}
	var locs []xref.Location
	declared := false
	for _, ref := range m.decls {
		named, ok := m.lookup(ref.path)
		if !ok {
			return nil, false
		}
		if named != field {
			continue
		}
		declared = true
		if includeDecl {
			locs = append(locs, ref.loc)
		}
	}
	for _, ref := range m.uses {
		named, ok := m.lookup(ref.path)
		if !ok {
			return nil, false
		}
		if named == field {
			locs = append(locs, ref.loc)
		}
	}
	if !declared || len(locs) == 0 {
		return nil, false
	}
	return sortedLocations(locs), true
}
