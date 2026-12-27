// Package filestat answers os.Stat from memory for the files whose changes a
// client reports.
package filestat

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// defaultRecheck is how long an answer is given from memory before the file
// system is asked again, behind that answer.
const defaultRecheck = time.Second

// maxEntries bounds what a Cache remembers.
const maxEntries = 1 << 16

// Kind is how a file changed.
type Kind int

// The ways a file changes.
const (
	Created Kind = iota + 1
	Changed
	Removed
)

// Change is a change to a file that the client had not reported.
type Change struct {
	Path string
	Kind Kind
}

// Cache answers Stat for watched files with what was last seen of them.
//
// It passes every call through until Watch, and after that still for what no
// watcher can be trusted with: files outside the roots, names the watcher was
// not asked for, and anything reached through a symbolic link. A remembered
// answer older than the recheck interval is given all the same, and checked
// against the file system behind it.
//
// A nil *Cache passes every call through.
type Cache struct {
	watched  func(name string) bool
	interval time.Duration
	spawn    func(func()) bool
	changed  func([]Change)

	mu       sync.Mutex
	watching bool
	roots    []string
	// generation counts Forget calls, so that what was read before one is not
	// remembered after it.
	generation uint64
	seen       map[string]*entry
	// direct says, per directory, whether no symbolic link leads to it.
	direct   map[string]bool
	queue    []string
	checking bool
}

// entry is what a Stat found.
type entry struct {
	info    fs.FileInfo
	err     error
	checked time.Time
	// names are the watched files of a directory.
	names []string
}

// Option configures a Cache.
type Option func(*Cache)

// WithRecheck sets the recheck interval.
func WithRecheck(d time.Duration) Option {
	return func(c *Cache) { c.interval = d }
}

// WithSpawn sets what runs a check in the background; it reports whether it
// did.
func WithSpawn(spawn func(func()) bool) Option {
	return func(c *Cache) { c.spawn = spawn }
}

// OnChange sets what is told of the changes a check found.
func OnChange(f func([]Change)) Option {
	return func(c *Cache) { c.changed = f }
}

// New returns a Cache whose watcher reports the files whose base name watched
// admits.
func New(watched func(name string) bool, opts ...Option) *Cache {
	c := &Cache{
		watched:  watched,
		interval: defaultRecheck,
		spawn: func(f func()) bool {
			go f()
			return true
		},
		changed: func([]Change) {},
		seen:    make(map[string]*entry),
		direct:  make(map[string]bool),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// AddRoot adds a directory the watcher covers.
func (c *Cache) AddRoot(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roots = append(c.roots, filepath.Clean(dir))
}

// RemoveRoot removes a directory added with AddRoot.
func (c *Cache) RemoveRoot(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	dir = filepath.Clean(dir)
	c.roots = slices.DeleteFunc(c.roots, func(r string) bool { return r == dir })
	c.forgetLocked()
}

// Watch records that the watcher reports changes under the roots from now on.
func (c *Cache) Watch() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.watching = true
	c.forgetLocked()
}

// Watching reports whether Watch was called.
func (c *Cache) Watching() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.watching
}

// Forget drops every remembered answer, to be called on anything that says a
// file may have changed.
func (c *Cache) Forget() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgetLocked()
}

func (c *Cache) forgetLocked() {
	c.generation++
	c.queue = nil
	clear(c.seen)
	clear(c.direct)
}

// Stat is os.Stat, answered from memory where the watcher allows it.
func (c *Cache) Stat(path string) (fs.FileInfo, error) {
	if c == nil {
		return os.Stat(path)
	}
	c.mu.Lock()
	if e, ok := c.seen[path]; ok {
		check := c.dueLocked(path, e)
		c.mu.Unlock()
		if check {
			c.start()
		}
		return e.info, e.err
	}
	generation := c.generation
	root, ok := c.rootLocked(path)
	c.mu.Unlock()
	if !ok {
		return os.Stat(path)
	}

	// Lstat answers as Stat does for all but a link, which is not kept.
	info, err := os.Lstat(path)
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return os.Stat(path)
	}
	if e, ok := c.entryFor(root, path, info, err); ok {
		c.mu.Lock()
		if c.generation == generation {
			if len(c.seen) >= maxEntries {
				c.forgetLocked()
			}
			c.seen[path] = e
		}
		c.mu.Unlock()
	}
	return info, err
}

// rootLocked returns the root path lies in, if the watcher reports on it.
func (c *Cache) rootLocked(path string) (string, bool) {
	if !c.watching {
		return "", false
	}
	for _, root := range c.roots {
		if rest, ok := strings.CutPrefix(path, root); ok && (rest == "" || rest[0] == filepath.Separator) {
			return root, true
		}
	}
	return "", false
}

// entryFor returns what to remember of path, under root, if the watcher would
// report a change of what info and err say of it.
func (c *Cache) entryFor(root, path string, info fs.FileInfo, err error) (*entry, bool) {
	e := &entry{info: info, err: err, checked: time.Now()}
	if err == nil && info.IsDir() {
		if !c.directDir(root, path) {
			return nil, false
		}
		names, readErr := c.names(path)
		e.names = names
		return e, readErr == nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	return e, c.watched(filepath.Base(path)) && c.directDir(root, filepath.Dir(path))
}

// directDir reports whether dir, under root, is reached from it without a
// symbolic link.
func (c *Cache) directDir(root, dir string) bool {
	c.mu.Lock()
	direct, ok := c.direct[dir]
	c.mu.Unlock()
	if ok {
		return direct
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	// The root itself may be a link: its watcher follows it.
	realRoot, rootErr := filepath.EvalSymlinks(root)
	realDir, dirErr := filepath.EvalSymlinks(dir)
	direct = rootErr == nil && dirErr == nil && realDir == filepath.Join(realRoot, rel)
	if dirErr == nil {
		c.mu.Lock()
		c.direct[dir] = direct
		c.mu.Unlock()
	}
	return direct
}

// names returns the watched files of dir, sorted.
func (c *Cache) names(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ent := range entries {
		if !ent.IsDir() && c.watched(ent.Name()) {
			names = append(names, ent.Name())
		}
	}
	return names, nil
}

// dueLocked queues path for a check if its answer has not been checked for
// the recheck interval, and reports whether one has to be started.
func (c *Cache) dueLocked(path string, e *entry) bool {
	now := time.Now()
	if now.Sub(e.checked) < c.interval {
		return false
	}
	e.checked = now
	c.queue = append(c.queue, path)
	if c.checking {
		return false
	}
	c.checking = true
	return true
}

func (c *Cache) start() {
	if !c.spawn(c.check) {
		c.mu.Lock()
		c.checking = false
		c.mu.Unlock()
	}
}

// check compares the queued answers with the file system until none is left.
func (c *Cache) check() {
	for {
		c.mu.Lock()
		paths := c.queue
		c.queue = nil
		entries := make([]*entry, len(paths))
		for i, path := range paths {
			entries[i] = c.seen[path]
		}
		if len(paths) == 0 {
			c.checking = false
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()

		stale := false
		var changes []Change
		for i, path := range paths {
			if entries[i] == nil {
				continue
			}
			found, differs := c.compare(path, entries[i])
			stale = stale || differs
			changes = append(changes, found...)
		}
		if stale {
			c.Forget()
		}
		if len(changes) > 0 {
			c.changed(changes)
		}
	}
}

// compare reports whether e no longer describes path, and the file changes
// that shows.
func (c *Cache) compare(path string, e *entry) (changes []Change, differs bool) {
	info, err := os.Lstat(path)
	switch {
	case e.err != nil:
		if err != nil {
			return nil, false
		}
		return []Change{{Path: path, Kind: Created}}, true
	case err != nil:
		if e.info.IsDir() {
			return removed(path, e.names, nil), true
		}
		return []Change{{Path: path, Kind: Removed}}, true
	case info.ModTime().Equal(e.info.ModTime()) && info.Size() == e.info.Size() && info.Mode().Type() == e.info.Mode().Type():
		return nil, false
	case !info.IsDir():
		return []Change{{Path: path, Kind: Changed}}, true
	}
	names, err := c.names(path)
	if err != nil {
		return nil, true
	}
	changes = removed(path, e.names, names)
	for _, name := range names {
		if !slices.Contains(e.names, name) {
			changes = append(changes, Change{Path: filepath.Join(path, name), Kind: Created})
		}
	}
	return changes, true
}

// removed returns the removal of every file of dir that was and is no longer.
func removed(dir string, was, is []string) []Change {
	var changes []Change
	for _, name := range was {
		if !slices.Contains(is, name) {
			changes = append(changes, Change{Path: filepath.Join(dir, name), Kind: Removed})
		}
	}
	return changes
}
