package rename

import (
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"sync"
	"time"
)

const (
	// cachedPrograms bounds the type-checked programs a Cache holds.
	cachedPrograms = 2
	// cacheLifetime is how long they are held: a rename follows its
	// prepareRename within the time it takes to type a name, and a program
	// pins the syntax and types of every package it checked.
	cacheLifetime = 2 * time.Minute
)

// Cache keeps what a rename read and type-checked for the next one over the
// same content, as the rename that follows a prepareRename is. The zero value
// is ready to use, and safe for concurrent use.
type Cache struct {
	mu       sync.Mutex
	seed     maphash.Seed
	headers  map[uint64]header // by content
	programs []cachedProgram   // most recently used last
	expiry   *time.Timer
}

// header is what a file's package clause and imports say.
type header struct {
	clause  string
	imports []string
}

type cachedProgram struct {
	key  uint64
	prog *program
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

// program returns the program cached under key.
func (c *Cache) program(key uint64) (*program, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.programs {
		if e.key == key {
			c.programs = append(append(c.programs[:i:i], c.programs[i+1:]...), e)
			return e.prog, true
		}
	}
	return nil, false
}

// keep holds prog under key for cacheLifetime.
func (c *Cache) keep(key uint64, prog *program) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.programs = append(c.programs, cachedProgram{key, prog})
	if over := len(c.programs) - cachedPrograms; over > 0 {
		c.programs = append([]cachedProgram(nil), c.programs[over:]...)
	}
	if c.expiry != nil {
		c.expiry.Stop()
	}
	c.expiry = time.AfterFunc(cacheLifetime, c.Drop)
}

// Drop releases the programs c holds.
func (c *Cache) Drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.programs = nil
	if c.expiry != nil {
		c.expiry.Stop()
		c.expiry = nil
	}
}

// key identifies the outcome of checking p's units: the workspace's graph and
// every file of it, and which units are checked how.
func (p *program) key(seed maphash.Seed) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	_, _ = fmt.Fprintf(&h, "%p\x00", p.src.Snapshot)
	for _, path := range sortedKeys(p.ws.packages) {
		for _, f := range p.ws.packages[path].files {
			_, _ = h.WriteString(f.path)
			var sum [8]byte
			binary.LittleEndian.PutUint64(sum[:], f.hash)
			_, _ = h.Write(sum[:])
		}
	}
	for _, u := range p.units {
		_, _ = fmt.Fprintf(&h, "%s\x00%t\x00", u.id(), u.bodies)
	}
	return h.Sum64()
}
