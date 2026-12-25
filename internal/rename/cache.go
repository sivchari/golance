package rename

import (
	"hash/maphash"
	"sync"
)

// Cache keeps what reading the workspace for one rename learned, for the
// next. The zero value is ready to use, and safe for concurrent use.
type Cache struct {
	mu      sync.Mutex
	seed    maphash.Seed
	headers map[uint64]header // by content
}

// header is what a file's package clause and imports say.
type header struct {
	clause  string
	imports []string
	locals  []string // what each import is named here, "" for by its own name
}

// hashSeed returns the seed of c's content hashes.
func (c *Cache) hashSeed() maphash.Seed {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seed == (maphash.Seed{}) {
		c.seed = maphash.MakeSeed()
	}
	return c.seed
}

// header returns the header of the content hashed to key, parsing it if c
// has not seen it.
func (c *Cache) header(key uint64, parse func() header) header {
	c.mu.Lock()
	h, ok := c.headers[key]
	c.mu.Unlock()
	if ok {
		return h
	}
	h = parse()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headers == nil {
		c.headers = make(map[uint64]header)
	}
	c.headers[key] = h
	return h
}
