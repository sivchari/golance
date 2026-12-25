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

// EncodeObjectPath is enc.For, safe to call while packages are being decoded.
func EncodeObjectPath(enc *objectpath.Encoder, obj types.Object) (objectpath.Path, error) {
	scopes.Lock()
	defer scopes.Unlock()
	return enc.For(obj)
}
