package rename

import (
	"bytes"
	"hash/maphash"
	"os"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/graph"
)

// Cache keeps what reading the workspace for one rename learned, for the
// next. The zero value is ready to use, and safe for concurrent use.
type Cache struct {
	mu      sync.Mutex
	seed    maphash.Seed
	headers map[uint64]header // by content
	// linknames has, by path, whether a file had a //go:linkname directive
	// when it was last read.
	linknames map[string]linkname
	// cgo has, by import path, whether a package of the graph cgoOf uses cgo.
	cgo   map[string]bool
	cgoOf *graph.Snapshot
}

// cgoUse returns what setCgoUse kept of the package at path of snapshot.
func (c *Cache) cgoUse(snapshot *graph.Snapshot, path string) (uses, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cgoOf != snapshot {
		return false, false
	}
	uses, ok = c.cgo[path]
	return uses, ok
}

// setCgoUse keeps whether the package at path of snapshot uses cgo, dropping
// what it kept of another graph.
func (c *Cache) setCgoUse(snapshot *graph.Snapshot, path string, uses bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cgoOf != snapshot || c.cgo == nil {
		c.cgoOf, c.cgo = snapshot, make(map[string]bool)
	}
	c.cgo[path] = uses
}

// linkname is what a file of a size and modification time had.
type linkname struct {
	size     int64
	modified time.Time
	has      bool
}

// hasLinkname reports whether the file at path has a //go:linkname directive.
// The answer for a file on disk is kept until its size or modification time
// changes; an unsaved one, as open says it may be, is read each time.
func (c *Cache) hasLinkname(path string, open bool, read func(string) ([]byte, error)) bool {
	var now linkname
	if !open {
		info, err := os.Stat(path)
		if err != nil {
			return false
		}
		now = linkname{size: info.Size(), modified: info.ModTime()}
		c.mu.Lock()
		last, ok := c.linknames[path]
		c.mu.Unlock()
		if ok && last.size == now.size && last.modified.Equal(now.modified) {
			return last.has
		}
	}
	data, err := read(path)
	if err != nil {
		return false
	}
	now.has = bytes.Contains(data, []byte("//go:linkname"))
	if !open {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.linknames == nil {
			c.linknames = make(map[string]linkname)
		}
		c.linknames[path] = now
	}
	return now.has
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
