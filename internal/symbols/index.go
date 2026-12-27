// Package symbols searches the declarations of a workspace and of its
// dependencies by name, as gopls's workspace/symbol does.
package symbols

import (
	"context"
	"maps"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Package is the files of one package.
type Package struct {
	Path string
	Name string
	// Workspace marks a package of the workspace, whose symbols rank above
	// the dependencies'.
	Workspace bool
	Files     []string
	// Key, from [Key], is non-zero for a package whose files never change.
	// What is parsed of the packages of one key is kept in one blob.
	Key uint64
}

// Index holds the declarations of a set of files, parsing each on the first
// search that needs it.
type Index struct {
	read  func(path string) ([]byte, error)
	cache Cache // nil if nothing is kept

	// mu serializes searches and guards entries, at and pending.
	mu      sync.Mutex
	entries []entry
	at      map[string]int // path -> entry
	// pending are the entries no search has finished with: those not parsed,
	// and, after a canceled search, those it had already parsed. Each is in it
	// once, so that no two goroutines parse one.
	pending []int

	// What was reported since the last search is held apart from mu, so that
	// reporting never waits for a search.
	nextMu sync.Mutex
	stale  map[string]bool // files that changed
	next   []Package       // the packages to search, nil if they did not change
}

type entry struct {
	path string
	pkg  *packageNames
	file *file // nil until parsed
	// uncached is set once the file may not be what its package's key names.
	uncached bool
	// queued is set while the entry is in Index.pending.
	queued bool
}

// packageNames is what a symbol's qualified name takes from its package.
type packageNames struct {
	path string
	// dottedPath and dottedName are path and the package name followed by
	// ".".
	dottedPath, dottedName string
	mask                   uint32
	workspace              bool
	key                    uint64 // see Package.Key
	entries                int    // how many entries are of this package
}

// Option configures an Index.
type Option func(*Index)

// WithCache keeps what is parsed of the packages that have a key in cache.
func WithCache(cache Cache) Option {
	return func(x *Index) { x.cache = cache }
}

// New returns an empty Index reading files with read.
func New(read func(path string) ([]byte, error), opts ...Option) *Index {
	x := &Index{read: read, at: map[string]int{}, stale: map[string]bool{}}
	for _, opt := range opts {
		opt(x)
	}
	return x
}

// SetPackages makes the files of packages, which must not change after, the
// ones searched from the next search on. A file of several packages belongs to
// the first.
func (x *Index) SetPackages(packages []Package) {
	x.nextMu.Lock()
	defer x.nextMu.Unlock()
	x.next = packages
	if x.next == nil {
		x.next = []Package{}
	}
}

// list makes the files of packages the entries, keeping what was parsed of
// those already there. x.mu is held.
func (x *Index) list(packages []Package) {
	old, oldAt := x.entries, x.at
	x.entries = make([]entry, 0, len(old))
	x.at = make(map[string]int, len(oldAt))
	x.pending = x.pending[:0]
	for i := range packages {
		p := &packages[i]
		names := &packageNames{
			path:       p.Path,
			dottedPath: p.Path + ".",
			dottedName: p.Name + ".",
			mask:       maskOf(p.Path) | maskOf(p.Name) | maskOf("."),
			workspace:  p.Workspace,
			key:        p.Key,
		}
		for _, path := range p.Files {
			if _, ok := x.at[path]; ok {
				continue
			}
			e := entry{path: path, pkg: names}
			names.entries++
			if j, ok := oldAt[path]; ok {
				e.file, e.uncached = old[j].file, old[j].uncached
			}
			x.at[path] = len(x.entries)
			x.entries = append(x.entries, e)
			if e.file == nil {
				x.queue(len(x.entries) - 1)
			}
		}
	}
}

// Changed reports that the content of path is no longer what was parsed.
func (x *Index) Changed(path string) {
	x.nextMu.Lock()
	defer x.nextMu.Unlock()
	x.stale[path] = true
}

// refresh parses the files a search is to see, those sees selects, and has
// not, leaving the others pending. x.mu is held.
func (x *Index) refresh(ctx context.Context, sees func(*entry) bool) error {
	x.apply()
	var due []int
	for _, i := range x.pending {
		if sees(&x.entries[i]) {
			due = append(due, i)
		}
	}
	if len(due) == 0 {
		return nil
	}
	short, err := x.load(ctx, due)
	if err != nil {
		return err
	}
	if err := x.parse(ctx, due); err != nil {
		return err
	}
	x.store(short)
	for _, i := range due {
		x.entries[i].queued = false
	}
	x.pending = slices.DeleteFunc(x.pending, func(i int) bool { return !x.entries[i].queued })
	return nil
}

// queue adds the entry i to pending unless it is in it. x.mu is held.
func (x *Index) queue(i int) {
	if !x.entries[i].queued {
		x.entries[i].queued = true
		x.pending = append(x.pending, i)
	}
}

// apply takes in what was reported since the last search. x.mu is held.
func (x *Index) apply() {
	x.nextMu.Lock()
	next, stale := x.next, x.stale
	x.next, x.stale = nil, map[string]bool{}
	x.nextMu.Unlock()
	if next != nil {
		x.list(next)
	}
	for path := range stale {
		i, ok := x.at[path]
		if !ok {
			continue
		}
		e := &x.entries[i]
		e.uncached = true
		if e.file != nil {
			e.file = nil
			x.queue(i)
		}
	}
}

// load gives the entries due what the cache has of them. For each key with an
// entry the cache has nothing of, it returns the files kept under the key.
// x.mu is held.
func (x *Index) load(ctx context.Context, due []int) (map[uint64]map[string]*file, error) {
	if x.cache == nil {
		return nil, nil
	}
	wanted := map[uint64][]int{}
	for _, i := range due {
		// Those a canceled search parsed are wanted too, for them to be stored.
		if e := &x.entries[i]; e.pkg.key != 0 && !e.uncached {
			wanted[e.pkg.key] = append(wanted[e.pkg.key], i)
		}
	}
	var mu sync.Mutex
	short := map[uint64]map[string]*file{}
	keys := slices.Collect(maps.Keys(wanted))
	err := each(ctx, len(keys), func(n int) {
		key := keys[n]
		var kept map[string]*file
		if blob, ok := x.cache.Load(key); ok {
			kept = decode(blob)
		}
		missed := false
		for _, i := range wanted[key] {
			if f, ok := kept[x.entries[i].path]; ok {
				x.entries[i].file = f
			} else {
				missed = true
			}
		}
		if missed {
			mu.Lock()
			defer mu.Unlock()
			short[key] = kept
		}
	})
	return short, err
}

// parse parses the entries due that have no file. x.mu is held.
func (x *Index) parse(ctx context.Context, due []int) error {
	return each(ctx, len(due), func(n int) {
		e := &x.entries[due[n]]
		if e.file != nil {
			return
		}
		// An unreadable file has no declarations until it changes.
		src, err := x.read(e.path)
		if err != nil {
			src, e.uncached = nil, true
		}
		e.file = parseFile(e.path, src)
	})
}

// each calls f with every number below n, on GOMAXPROCS goroutines, until ctx
// ends, and returns its error.
func each(ctx context.Context, n int, f func(int)) error {
	var (
		wg   sync.WaitGroup
		next atomic.Int64
	)
	for range min(n, runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				f(i)
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}

// store adds, to the files kept under each key of short, those of the packages
// parsed whole. What other packages of the key left there stays. x.mu is held.
func (x *Index) store(short map[uint64]map[string]*file) {
	parsed := map[*packageNames]int{}
	for i := range x.entries {
		if e := &x.entries[i]; e.file != nil && !e.uncached {
			parsed[e.pkg]++
		}
	}
	grown := map[uint64]map[string]*file{}
	for i := range x.entries {
		e := &x.entries[i]
		files, ok := short[e.pkg.key]
		if !ok || parsed[e.pkg] != e.pkg.entries {
			continue
		}
		if files == nil {
			files = map[string]*file{}
			short[e.pkg.key] = files
		}
		files[e.path] = e.file
		grown[e.pkg.key] = files
	}
	blobs := make(map[uint64][]byte, len(grown))
	for key, files := range grown {
		blobs[key] = encode(files)
	}
	if len(blobs) > 0 {
		x.cache.Store(blobs)
	}
}
