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

// declared returns what Declarations answers for the member obj.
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
	for _, member := range e.members(pkg)[memberName{obj.Name(), method}] {
		if samePlace(fset.Position(member.Pos()), at) {
			return member
		}
	}
	return nil
}

// memberName is what the members of a package are looked up by.
type memberName struct {
	name   string
	method bool // an interface method, a struct field otherwise
}

// members returns the struct fields and explicit interface methods of the
// package-level types of pkg, those of one name in the order of the types in
// scope. The caller holds pkg.
func (e *PathEncoder) members(pkg *types.Package) map[memberName][]types.Object {
	if found, ok := e.declaredMembers[pkg]; ok {
		return found
	}
	found := make(map[memberName][]types.Object)
	add := func(member types.Object, method bool) {
		key := memberName{member.Name(), method}
		found[key] = append(found[key], member)
	}
	scope := pkg.Scope()
	// Names sorts them anew on every call, which is why the answer is kept.
	for _, name := range scope.Names() {
		t, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || t.IsAlias() {
			continue
		}
		switch u := t.Type().Underlying().(type) {
		case *types.Interface:
			for i := range u.NumExplicitMethods() {
				add(u.ExplicitMethod(i), true)
			}
		case *types.Struct:
			for i := range u.NumFields() {
				add(u.Field(i), false)
			}
		}
	}
	// A package still being filled gets members after this.
	if e.complete[pkg] {
		if e.declaredMembers == nil {
			e.declaredMembers = make(map[*types.Package]map[memberName][]types.Object)
		}
		e.declaredMembers[pkg] = found
	}
	return found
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
