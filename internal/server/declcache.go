package server

import (
	"hash/maphash"
	"sync"

	"github.com/sivchari/golance/internal/langfeat"
)

// declKept is how many declarations read from other packages' files are kept.
const declKept = 32

// declSeed seeds the hashes of the files declarations are read from.
var declSeed = maphash.MakeSeed()

// declSite is where the identifier a declaration declares is written.
type declSite struct {
	file      string
	line, col uint32
	name      string
}

// keptDecl is a declaration and the hash of the file's text it was read from.
type keptDecl struct {
	sum  uint64
	decl langfeat.Declaration
}

// declCache keeps the declarations last read from other packages' files:
// signature help asks about the same callee at every keystroke, and a file
// declaring one can take milliseconds to parse. Only the declaration itself
// is kept, not the rest of its file. The zero value is ready for use.
type declCache struct {
	mu   sync.Mutex
	kept map[declSite]keptDecl
}

// get returns the declaration kept for site, if it was read from the text that
// hashes to sum.
func (c *declCache) get(site declSite, sum uint64) (langfeat.Declaration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k, ok := c.kept[site]
	if !ok || k.sum != sum {
		return langfeat.Declaration{}, false
	}
	return k.decl, true
}

// put keeps decl, read from the text that hashes to sum, for site.
func (c *declCache) put(site declSite, sum uint64, decl langfeat.Declaration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kept == nil {
		c.kept = make(map[declSite]keptDecl, declKept)
	}
	if _, ok := c.kept[site]; !ok && len(c.kept) >= declKept {
		// Any one makes room: what is being asked about is read again at most
		// once before it is back.
		for old := range c.kept {
			delete(c.kept, old)
			break
		}
	}
	c.kept[site] = keptDecl{sum: sum, decl: decl}
}
