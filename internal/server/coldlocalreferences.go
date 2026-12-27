package server

// This file answers references to what a function declares, while the index is
// being built: the check of its file already has every use.

import (
	"go/ast"
	"go/types"
	"math"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/xref"
)

// isLocal reports whether obj is declared inside a function or a type's
// declaration, so that nothing outside its file can name it.
func isLocal(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Label:
		return true
	case *types.Var:
		if o.IsField() {
			return false
		}
	case *types.Const, *types.TypeName:
	default:
		return false
	}
	return obj.Pkg() != nil && obj.Parent() != nil && obj.Parent() != obj.Pkg().Scope()
}

// xrefLocation returns where id stands, as the index records it: in bytes. ok
// is false for a file cp does not hold the text of.
func xrefLocation(cp *check.CheckedPackage, id *ast.Ident) (xref.Location, bool) {
	start, end := cp.FileSet().Position(id.Pos()), cp.FileSet().Position(id.End())
	if _, ok := cp.FileText(start.Filename); !ok || start.Line > math.MaxInt32 {
		return xref.Location{}, false
	}
	return xref.Location{File: start.Filename, Line: uint32(start.Line), Col: uint32(start.Column), EndCol: uint32(end.Column)}, true //nolint:gosec // bounded by the file
}

// localReferences returns where cp names the local obj, and where it declares
// it if includeDecl. ok is false where the index has to answer: if cp has an
// error that can hide a use, and for an object no identifier declares, as the
// variable of a type switch, which the index records in its own way.
func localReferences(cp *check.CheckedPackage, obj types.Object, includeDecl bool) (locs []xref.Location, ok bool) {
	if !cp.Sound() {
		return nil, false
	}
	var decl *ast.Ident
	for id, declared := range cp.Info().Defs {
		if declared == obj {
			decl = id
			break
		}
	}
	if decl == nil {
		return nil, false
	}
	add := func(id *ast.Ident) {
		if loc, ok := xrefLocation(cp, id); ok {
			locs = append(locs, loc)
		}
	}
	for id, used := range cp.Info().Uses {
		if used == obj {
			add(id)
		}
	}
	if includeDecl {
		add(decl)
	}
	return sortedLocations(locs), true
}
