package xref

import (
	"slices"
	"sync"

	"github.com/sivchari/golance/internal/store"
)

// maxCachedMethodEntries bounds the method entries a methodCache holds, a few
// megabytes' worth.
const maxCachedMethodEntries = 1 << 17

// methodCache holds, per facts blob, a package's method entries grouped by
// receiver type. An implementation query asks for one type's entries once per
// method name it looks up, and reading them means reading and decoding the
// package's whole blob. A blob key names its content, so an entry never goes
// stale.
type methodCache struct {
	mu      sync.Mutex
	blobs   map[uint64]map[uint64][]store.MethodSymbolEntry
	entries int
}

// get returns typeIDHash's entries in blobKey's blob, and whether the blob is
// cached. The slice must not be changed.
func (c *methodCache) get(blobKey, typeIDHash uint64) ([]store.MethodSymbolEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	types, ok := c.blobs[blobKey]
	return types[typeIDHash], ok
}

// put records the method entries of blobKey's blob, dropping every other blob
// first if there is no room.
func (c *methodCache) put(blobKey uint64, methods []store.MethodSymbolEntry) map[uint64][]store.MethodSymbolEntry {
	types := make(map[uint64][]store.MethodSymbolEntry)
	for _, m := range methods {
		types[m.Entry.TypeSymbolIDHash] = append(types[m.Entry.TypeSymbolIDHash], m)
	}
	for id, entries := range types {
		types[id] = slices.Clip(entries)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blobs == nil || c.entries+len(methods) > maxCachedMethodEntries {
		c.blobs, c.entries = make(map[uint64]map[uint64][]store.MethodSymbolEntry), 0
	}
	if _, ok := c.blobs[blobKey]; !ok {
		c.blobs[blobKey] = types
		c.entries += len(methods)
	}
	return types
}
