package typecheck

import (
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

// ObjectString is [types.ObjectString], which looks obj up in its package's
// scope, safe to call while packages are being decoded. qf must not decode.
func ObjectString(obj types.Object, qf types.Qualifier) (s string) {
	ReadScopes(func() { s = types.ObjectString(obj, qf) })
	return s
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
	// Declaring, when set, returns the import path of the package holding the
	// file filename among from and what it imports, "" if none does.
	Declaring func(from, filename string) string
	// Import, when set, returns the package of an import path decoded in full.
	Import func(path string) (*types.Package, error)
	// Renamed holds the SymbolIDs to write in place of others.
	Renamed map[string]string

	enc objectpath.Encoder
	// complete holds the packages seen decoded in full, which nothing writes
	// into any more, so that their objects need no lock.
	complete map[*types.Package]bool
	fields   map[*types.Var]*types.Var   // what CanonicalField answered
	methods  map[*types.Func]*types.Func // what CanonicalMethod answered
}

// For is [objectpath.Encoder.For].
func (e *PathEncoder) For(obj types.Object) (objectpath.Path, error) {
	pkg := obj.Pkg()
	defer e.hold(pkg)()
	if pkg != nil && !e.complete[pkg] {
		// The Encoder would remember the names of a scope still being filled.
		return objectpath.For(obj)
	}
	return e.enc.For(obj)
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
