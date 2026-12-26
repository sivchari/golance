package typecheck

import (
	"go/token"
	"go/types"
	"sync"

	"golang.org/x/tools/go/types/objectpath"
)

// scopes keeps decodes, which write into the scopes of packages that other
// goroutines may already reach through their objects, apart from the readers
// of those scopes. Decodes share it, each [Cache] taking turns among its own,
// and a reader takes it alone.
//
// A package an Importer returned is complete and no longer written into, so
// only reading the package of an arbitrary object needs this.
var scopes sync.RWMutex

// ReadScopes runs read, which may look into the scope or the import list of
// any package, while no decode is writing into one. read must not decode.
func ReadScopes(read func()) {
	scopes.Lock()
	defer scopes.Unlock()
	read()
}

// ObjectPath is [objectpath.For], safe to call while packages are being
// decoded.
func ObjectPath(obj types.Object) (objectpath.Path, error) {
	scopes.Lock()
	defer scopes.Unlock()
	return objectpath.For(obj)
}

// PathEncoder is an [objectpath.Encoder] safe to use while packages are being
// decoded. The zero value is ready to use, by one goroutine at a time.
type PathEncoder struct {
	enc objectpath.Encoder
	// complete holds the packages seen decoded in full, which nothing writes
	// into any more, so that their objects need no lock.
	complete map[*types.Package]bool
	fields   map[*types.Var]*types.Var // what CanonicalField answered
}

// For is [objectpath.Encoder.For].
func (e *PathEncoder) For(obj types.Object) (objectpath.Path, error) {
	defer e.hold(obj.Pkg())()
	return e.enc.For(obj)
}

// CanonicalField returns the object standing for the field v whichever export
// data v was decoded from, v itself if fset does not place it.
//
// Types defined from another share its struct's fields, but the export data of
// a package naming one of them writes the struct out again, so one field can be
// several objects, which objectpath names differently. The field of v's name,
// declared at v's position, of the first type in scope order having one is
// returned: the one objectpath names where the struct is shared.
func (e *PathEncoder) CanonicalField(v *types.Var, fset *token.FileSet) *types.Var {
	if canonical, ok := e.fields[v]; ok {
		return canonical
	}
	if v.Pkg() == nil {
		return v
	}
	defer e.hold(v.Pkg())()
	canonical := firstDeclaring(v, fset)
	if e.fields == nil {
		e.fields = make(map[*types.Var]*types.Var)
	}
	e.fields[v] = canonical
	return canonical
}

// hold keeps decodes from writing into pkg, if one still may, until release is
// called.
func (e *PathEncoder) hold(pkg *types.Package) (release func()) {
	if pkg == nil || e.complete[pkg] {
		return func() {}
	}
	scopes.Lock()
	if pkg.Complete() {
		if e.complete == nil {
			e.complete = make(map[*types.Package]bool)
		}
		e.complete[pkg] = true
	}
	return scopes.Unlock
}

// firstDeclaring returns the field of v's name and position that the first
// package-level struct type having one declares, v if there is none.
func firstDeclaring(v *types.Var, fset *token.FileSet) *types.Var {
	at := fset.Position(v.Pos())
	if !at.IsValid() {
		return v
	}
	scope := v.Pkg().Scope()
	for _, name := range scope.Names() {
		t, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || t.IsAlias() {
			continue
		}
		st, ok := t.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for f := range st.Fields() {
			if f.Name() == v.Name() && fset.Position(f.Pos()) == at {
				return f
			}
		}
	}
	return v
}
