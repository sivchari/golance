package typecheck

import (
	"go/token"
	"go/types"
)

// A type defined from another shares its struct's fields or its interface's
// methods. The export data of a package naming such a type writes them out
// again, so one member decodes into several objects: a field under its
// package, which may be left half decoded, and a method under the package of
// the type. Only the position stays that of the declaration.

// CanonicalField returns the object standing for the field v whichever export
// data v was decoded from, v itself if fset does not place it.
//
// It is the field of the first type in scope order having one of v's name at
// v's position: the one objectpath names where the struct is shared.
func (e *PathEncoder) CanonicalField(v *types.Var, fset *token.FileSet) *types.Var {
	if canonical, ok := e.fields[v]; ok {
		return canonical
	}
	at := fset.Position(v.Pos())
	if v.Pkg() == nil || !at.IsValid() {
		return v
	}
	canonical := v
	if f, ok := e.memberAt(e.loaded(v.Pkg(), v.Pkg().Path()), fset, v, at).(*types.Var); ok {
		canonical = f
	}
	if e.fields == nil {
		e.fields = make(map[*types.Var]*types.Var)
	}
	e.fields[v] = canonical
	return canonical
}

// CanonicalMethod is CanonicalField for a method of an interface, any other
// method being itself.
func (e *PathEncoder) CanonicalMethod(fn *types.Func, fset *token.FileSet) *types.Func {
	if canonical, ok := e.methods[fn]; ok {
		return canonical
	}
	at := fset.Position(fn.Pos())
	if !isInterfaceMethod(fn) || !at.IsValid() {
		return fn
	}
	canonical := fn
	if m, ok := e.memberAt(e.loaded(fn.Pkg(), e.declaringPath(fn, at)), fset, fn, at).(*types.Func); ok {
		canonical = m
	}
	if e.methods == nil {
		e.methods = make(map[*types.Func]*types.Func)
	}
	e.methods[fn] = canonical
	return canonical
}

// decoder is an importer of export data that can place what it decoded.
type decoder interface {
	// FileSet is the set of the positions of what was decoded, nil if unknown.
	FileSet() *token.FileSet
	// Decoded reports whether pkg is one decoded from export data.
	Decoded(pkg *types.Package) bool
}

// RecordDeclared puts in info.Uses, for each field and method that pkg reaches
// and objectpath cannot name where go/types found it, the object of the
// declaring package, so that it can be looked up like any other.
//
// pkg was checked importing through imp, which decodes what is recorded. It
// does nothing if imp cannot place what it decoded.
func (e *PathEncoder) RecordDeclared(pkg *types.Package, info *types.Info, imp types.ImporterFrom) {
	dec, ok := imp.(decoder)
	if !ok || dec.FileSet() == nil {
		return
	}
	e.Import = func(path string) (*types.Package, error) { return imp.ImportFrom(path, "", 0) }
	recorded := make(map[types.Object]types.Object)
	for id, obj := range info.Uses {
		if !isMember(obj) || obj.Pkg() == pkg || !dec.Decoded(obj.Pkg()) {
			continue
		}
		declared, ok := recorded[obj]
		if !ok {
			declared = e.declared(obj, dec.FileSet())
			recorded[obj] = declared
		}
		info.Uses[id] = declared
	}
}

// isMember reports whether obj is a struct field or an interface method of a
// package.
func isMember(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Var:
		return o.IsField() && o.Pkg() != nil
	case *types.Func:
		return isInterfaceMethod(o)
	}
	return false
}

// declared returns what RecordDeclared records for obj.
func (e *PathEncoder) declared(obj types.Object, fset *token.FileSet) types.Object {
	switch o := obj.(type) {
	case *types.Var:
		origin := o.Origin()
		if _, err := e.For(origin); err == nil {
			return obj
		}
		if f := e.CanonicalField(origin, fset); f != origin {
			return f
		}
	case *types.Func:
		at := fset.Position(o.Pos())
		if at.IsValid() && e.declaringPath(o, at) != o.Pkg().Path() {
			return e.CanonicalMethod(o.Origin(), fset)
		}
	}
	return obj
}

// declaringPath returns the import path of the package declaring fn, at at.
func (e *PathEncoder) declaringPath(fn *types.Func, at token.Position) string {
	from := fn.Pkg().Path()
	if e.Declaring != nil {
		if path := e.Declaring(from, at.Filename); path != "" {
			return path
		}
	}
	return from
}

// loaded returns the package of path decoded in full, pkg where that is it or
// Import cannot.
func (e *PathEncoder) loaded(pkg *types.Package, path string) *types.Package {
	release := e.hold(pkg)
	complete := e.complete[pkg]
	release()
	if e.Import == nil || complete && pkg.Path() == path {
		return pkg
	}
	if p, err := e.Import(path); err == nil && p != nil {
		return p
	}
	return pkg
}

// memberAt returns the field or interface method of obj's name that a
// package-level type of pkg declares on the line of at, the first type in scope
// order having one, nil if none does.
func (e *PathEncoder) memberAt(pkg *types.Package, fset *token.FileSet, obj types.Object, at token.Position) types.Object {
	defer e.hold(pkg)()
	_, method := obj.(*types.Func)
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		t, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || t.IsAlias() {
			continue
		}
		for member := range members(t.Type().Underlying(), method) {
			if member.Name() == obj.Name() && samePlace(fset.Position(member.Pos()), at) {
				return member
			}
		}
	}
	return nil
}

// members yields the explicit methods of an interface t if method, the fields
// of a struct t otherwise.
func members(t types.Type, method bool) func(yield func(types.Object) bool) {
	return func(yield func(types.Object) bool) {
		switch u := t.(type) {
		case *types.Interface:
			for i := 0; method && i < u.NumExplicitMethods(); i++ {
				if !yield(u.ExplicitMethod(i)) {
					return
				}
			}
		case *types.Struct:
			for i := 0; !method && i < u.NumFields(); i++ {
				if !yield(u.Field(i)) {
					return
				}
			}
		}
	}
}

// samePlace reports whether a and b place one declaration. A position decoded
// from export data keeps its line but not its column, which reads as 1.
func samePlace(a, b token.Position) bool {
	return a.Filename == b.Filename && a.Line == b.Line && (a.Column == b.Column || a.Column == 1 || b.Column == 1)
}

// isInterfaceMethod reports whether fn is a method of an interface.
func isInterfaceMethod(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	return recv != nil && fn.Pkg() != nil && types.IsInterface(recv.Type())
}
