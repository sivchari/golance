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
}

// For is [objectpath.Encoder.For].
func (e *PathEncoder) For(obj types.Object) (objectpath.Path, error) {
	pkg := obj.Pkg()
	if pkg == nil || e.complete[pkg] {
		return e.enc.For(obj)
	}
	scopes.Lock()
	defer scopes.Unlock()
	if pkg.Complete() {
		if e.complete == nil {
			e.complete = make(map[*types.Package]bool)
		}
		e.complete[pkg] = true
	}
	return e.enc.For(obj)
}
