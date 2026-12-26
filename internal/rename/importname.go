package rename

import (
	"go/ast"
	"go/types"
	"slices"
)

// ImportName renames name, under which one of cp's files imports a package,
// to newName: the import spec and the file's uses of it, adding, changing or
// removing the spec's alias. cp must have no parse error and no type error
// but unused variables and imports.
//
// It returns a *RefusalError if newName would clash with, or shadow, what the
// file already names.
func ImportName(cp *Checked, name *types.PkgName, newName string) (Direct, error) {
	if err := checkName(name.Name(), newName); err != nil {
		return Direct{}, err
	}
	if newName == initName {
		return Direct{}, refusef("%q is not a valid imported package name", newName)
	}
	return importEdits(cp, name, newName, name.Imported().Name())
}

// importEdits is ImportName for an imported package whose own name is
// declared once the rename is done.
func importEdits(cp *Checked, name *types.PkgName, newName, declared string) (Direct, error) {
	file, spec := cp.importOf(name)
	if spec == nil {
		return Direct{}, ErrNoIdentifier
	}
	path := cp.filename(file.Package)
	content, ok := cp.Content(path)
	if !ok {
		return Direct{}, refusef("the content of %s is not available", path)
	}
	if cp.Package.Scope().Lookup(newName) != nil {
		return Direct{}, refusef("%q is already declared in package %s", newName, cp.Package.Name())
	}
	if name.Parent().Lookup(newName) != nil {
		return Direct{}, refusef("%q is already imported in this file", newName)
	}

	var uses []*ast.Ident
	for id, obj := range cp.Info.Uses {
		switch {
		case obj == name:
			uses = append(uses, id)
		case obj == types.Universe.Lookup(newName) && cp.filename(id.Pos()) == path:
			return Direct{}, refusef("renaming %q to %q would shadow the predeclared %s used in this file", name.Name(), newName, newName)
		}
	}
	for _, id := range uses {
		// What package and file declare is excluded above, so what else is
		// found here is a local one.
		_, found := cp.Package.Scope().Innermost(id.Pos()).LookupParent(newName, id.Pos())
		if found != nil && found.Parent() != types.Universe {
			return Direct{}, refusef("renaming %q to %q: a use would be shadowed by a local declaration", name.Name(), newName)
		}
	}

	offset := func(n ast.Node) int { return cp.Fset.PositionFor(n.Pos(), false).Offset }
	alias := ""
	if declared != newName {
		alias = newName + " "
	}
	edits := []Edit{{Start: offset(spec), End: offset(spec.Path), NewText: alias}}
	for _, id := range uses {
		edits = append(edits, Edit{Start: offset(id), End: offset(id) + len(id.Name), NewText: newName})
	}
	slices.SortFunc(edits, func(a, b Edit) int { return a.Start - b.Start })
	return Direct{Edits: map[string][]Edit{path: edits}, Content: map[string][]byte{path: content}}, nil
}

// importOf returns the import spec declaring name and its file.
func (cp *Checked) importOf(name *types.PkgName) (*ast.File, *ast.ImportSpec) {
	for _, file := range cp.Files {
		for _, spec := range file.Imports {
			declared := cp.Info.Implicits[spec]
			if spec.Name != nil {
				declared = cp.Info.Defs[spec.Name]
			}
			if declared == name {
				return file, spec
			}
		}
	}
	return nil, nil
}
