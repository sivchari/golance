package depexport

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"log"
	"slices"
	"sync"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

const unsafePath = "unsafe"

// maxSharedDecodedBytes is the export data decoded into one shared set before
// checks start another. A larger budget saves decoding CPU and keeps that much
// more resident.
const maxSharedDecodedBytes = 32 << 20

// maxLocalBytes bounds the in-memory export data of packages that are never
// persisted (workspace packages); past it, the whole set is dropped.
const maxLocalBytes = 64 << 20

// Prefetch produces and persists export data for pkgPaths and everything
// they import, type-checking independent packages in parallel, so later
// ExportData calls for any of them are plain CAS reads. It is best effort: a
// package that fails, or that Cache never persists, is left for ExportData
// to resolve and report. It returns early once ctx is done.
func (c *Cache) Prefetch(ctx context.Context, pkgPaths []string) {
	if c.cas == nil {
		return
	}
	w := c.newWalker()
	b := c.newBuilder()
	var tasks []*task
	for _, path := range pkgPaths {
		if path == unsafePath {
			continue
		}
		if n := w.node(path); n != nil && n.persist {
			tasks = append(tasks, b.schedule(ctx, n))
		}
	}
	for _, t := range tasks {
		select {
		case <-t.done:
		case <-ctx.Done():
			return
		}
	}
}

// buildResult is one package's export data. data is nil when the blob was
// persisted and is read back from the CAS on demand, so a large closure does
// not stay resident while it is built.
type buildResult struct {
	data []byte
	// export, if set, writes the export data of a package checked from
	// source, once, and returns it unless it persisted it. A dependent
	// checked against the same decoded set does not call it.
	export   func() ([]byte, error)
	complete bool
	err      error
}

type task struct {
	n *node
	// ready is closed once a dependent can be checked against the package,
	// done once it and everything below it that is persisted has been.
	ready, done chan struct{}
	res         buildResult // valid once ready is closed
}

// builder schedules the packages of one resolution bottom-up: each runs once
// all of its imports have their export data.
type builder struct {
	c      *Cache
	tasks  map[*node]*task // only touched by the scheduling goroutine
	budget int64           // maxSharedDecodedBytes
	// lazy leaves the export data of a package never persisted unwritten
	// until it is asked for: a Closure lives to be asked, and its checks take
	// the packages as they are.
	lazy bool

	mu     sync.Mutex
	shared *decoded
}

// decoded is a set of decoded dependency packages, holding one instance of each
// path. The checks of one resolution share it, so a package imported throughout
// a closure is decoded and held once, not once per check running. It never
// outlives its builder: only there does a path mean one version of a package.
type decoded struct {
	fset  *token.FileSet
	cache *typecheck.Cache
}

func newDecoded() *decoded {
	return &decoded{fset: token.NewFileSet(), cache: typecheck.NewCache()}
}

// share returns the set for a check starting now. The set only ever holds
// complete export data: see build.
func (b *builder) share() *decoded {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shared == nil || b.shared.cache.Bytes() > b.budget {
		b.shared = newDecoded()
	}
	return b.shared
}

func (c *Cache) newBuilder() *builder {
	return &builder{c: c, tasks: make(map[*node]*task), budget: maxSharedDecodedBytes}
}

// schedule returns n's task, starting it (and, first, its imports' tasks)
// unless n's export data is already persisted.
func (b *builder) schedule(ctx context.Context, n *node) *task {
	if t, ok := b.tasks[n]; ok {
		return t
	}
	t := &task{n: n, ready: make(chan struct{}), done: make(chan struct{})}
	b.tasks[n] = t
	var deps map[string]*task
	res, held := b.c.held(n)
	if held {
		t.res = res
		close(t.ready)
		if res.export == nil {
			close(t.done)
			return t
		}
	} else {
		deps = make(map[string]*task, len(n.deps))
		for path, dep := range n.deps {
			deps[path] = b.schedule(ctx, dep)
		}
	}
	go func() {
		defer close(t.done)
		if !held {
			t.res = b.run(ctx, n, deps)
			close(t.ready)
		}
		if n.persist {
			b.c.persist(t)
		}
		for _, d := range deps {
			<-d.done
		}
	}()
	return t
}

// persist writes t's export data, if that is still to be done, whether or not
// the resolution that checked it is still wanted: what was checked stays
// pending until it is written. It takes none of the checks' slots: those
// waiting for one are what a caller waits for.
func (c *Cache) persist(t *task) {
	if t.res.export == nil {
		return
	}
	c.writers <- struct{}{}
	defer func() { <-c.writers }()
	// A failure reaches whoever asks for the data.
	_, _ = t.res.export()
}

// run waits for deps and a free slot, then builds n. Concurrent resolutions
// reaching the same key share one build.
func (b *builder) run(ctx context.Context, n *node, deps map[string]*task) buildResult {
	c := b.c
	for _, d := range deps {
		select {
		case <-d.ready:
		case <-ctx.Done():
			return buildResult{err: ctx.Err()}
		}
	}
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return buildResult{err: ctx.Err()}
	}
	defer func() { <-c.slots }()
	if err := ctx.Err(); err != nil {
		return buildResult{err: err}
	}

	v, err, _ := c.sf.Do(fmt.Sprintf("\x00%s\x00%x", n.pkgPath, n.key), func() (res any, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("depexport: check %s panicked: %v", n.pkgPath, r)
			}
		}()
		// Detached: another resolution may be waiting on this same flight.
		return b.build(context.WithoutCancel(ctx), n, deps)
	})
	if err != nil {
		return buildResult{err: err}
	}
	res, ok := v.(buildResult)
	if !ok {
		return buildResult{err: fmt.Errorf("depexport: singleflight for %s returned %T, want buildResult", n.pkgPath, v)}
	}
	return res
}

// build type-checks n against its imports' packages and arranges for the
// result to be persisted when it is complete and n allows it. Every import is
// taken from one set, checked from source or decoded, so package identity
// cannot split. A check with an incomplete or unresolvable import has a set to
// itself, so that what stands in for the missing part is not inherited by
// another.
//
// A complete package joins its set as it is: its dependents there start
// without waiting for its export data, which is written when something wants
// it.
func (b *builder) build(ctx context.Context, n *node, deps map[string]*task) (buildResult, error) {
	c := b.c
	if res, ok := c.held(n); ok {
		return res, nil
	}
	// An incomplete result is held nowhere but the run's memo, where a flight
	// that ended since the caller looked has left it.
	if e, known := c.memoized(n.pkgPath); known && e.ok {
		return buildResult{data: e.data, complete: e.complete}, nil
	}
	imp := &depImporter{c: c, ctx: ctx, deps: deps}
	if allComplete(deps) {
		imp.decoded, imp.shared = b.share(), true
	} else {
		imp.decoded = newDecoded()
	}
	pkg, firstErr, err := c.provider.CheckDecls(ctx, n.pkgPath, imp.decoded.fset, imp, n.readFile)
	if err == nil && imp.needsOwnSet {
		imp = &depImporter{c: c, ctx: ctx, deps: deps, decoded: newDecoded()}
		pkg, firstErr, err = c.provider.CheckDecls(ctx, n.pkgPath, imp.decoded.fset, imp, n.readFile)
	}
	if err != nil {
		return buildResult{}, fmt.Errorf("depexport: check %s: %w", n.pkgPath, err)
	}
	if firstErr == "" {
		firstErr = imp.failure
	}
	if firstErr == "" && !imp.incomplete {
		// Without a place in the set, dependents decode it as any other.
		if imp.shared && !importsC(pkg) {
			imp.decoded.cache.Add(pkg)
		}
		return b.faultless(n, imp.decoded, pkg)
	}
	blob, err := encode(pkg, imp.decoded.fset, firstErr, func(blob []byte) error {
		return typecheck.VerifyExport(blob, imp.decoded.fset, n.pkgPath, imp.decoded.cache)
	})
	if err != nil {
		return buildResult{}, err
	}
	// Incomplete results are correct for the caller at hand but may not be
	// for the next one (see the package doc), so they are never persisted.
	e := c.memoize(n.pkgPath, memoEntry{data: blob, ok: true})
	return buildResult{data: e.data, complete: e.complete}, nil
}

// importsC reports whether pkg, checked from source, holds the package go/types
// makes up for "C". Each check makes its own, so two such packages in one set
// would read as two packages of one path; decoded from export data, pkg holds
// none.
func importsC(pkg *types.Package) bool {
	return slices.ContainsFunc(pkg.Imports(), func(p *types.Package) bool { return p.Path() == "C" })
}

// faultless is the result of pkg, n's package checked without a fault into set.
// Its export data is written now unless something writes it later: b is lazy,
// or the caller persists it.
func (b *builder) faultless(n *node, set *decoded, pkg *types.Package) (buildResult, error) {
	c := b.c
	res := buildResult{complete: true, export: sync.OnceValues(func() ([]byte, error) {
		return c.write(n, set, pkg)
	})}
	// Called within the flight, so that whoever comes after it finds the
	// package, pending or written, instead of checking it again.
	switch {
	case n.persist:
		c.setPending(n.key, res)
	case !b.lazy:
		blob, err := res.export()
		if err != nil {
			return buildResult{}, err
		}
		return buildResult{data: blob, complete: true}, nil
	}
	return res, nil
}

// write encodes pkg, n's package checked without a fault into set, and keeps
// it: in the CAS, or, for a package never persisted, in memory. It returns the
// data unless the CAS has it.
func (c *Cache) write(n *node, set *decoded, pkg *types.Package) ([]byte, error) {
	if n.persist {
		defer c.setPending(n.key, buildResult{})
	}
	blob, err := encode(pkg, set.fset, "", func(blob []byte) error {
		return typecheck.VerifyExport(blob, set.fset, n.pkgPath, set.cache)
	})
	if err != nil {
		return nil, err
	}
	if !n.persist {
		c.hold(n.key, blob)
		return blob, nil
	}
	if err := c.cas.Put(n.key, blob); err != nil {
		log.Printf("depexport: persist export data for %s: %v", n.pkgPath, err)
		return blob, nil
	}
	return nil, nil
}

// allComplete reports whether every task's export data is complete.
func allComplete(tasks map[string]*task) bool {
	for _, t := range tasks {
		if !t.res.complete {
			return false
		}
	}
	return true
}

// setPending records res, a package checked but not yet persisted under key, or,
// given no export data to write, forgets it.
func (c *Cache) setPending(key uint64, res buildResult) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if res.export == nil {
		delete(c.pending, key)
		return
	}
	c.pending[key] = res
}

// held returns n's export data if it has already been produced: persisted in
// the CAS, or about to be, or, for a package never persisted, still in memory.
// All are addressed by n.key, which covers everything the data depends on, so
// none can be stale.
func (c *Cache) held(n *node) (buildResult, bool) {
	if n.persist {
		c.pendingMu.Lock()
		res, ok := c.pending[n.key]
		c.pendingMu.Unlock()
		if ok {
			return res, true
		}
		return buildResult{complete: true}, c.cas.Has(n.key)
	}
	c.localMu.Lock()
	defer c.localMu.Unlock()
	blob, ok := c.local[n.key]
	return buildResult{data: blob, complete: true}, ok
}

// hold keeps a never-persisted package's export data in memory.
func (c *Cache) hold(key uint64, blob []byte) {
	c.localMu.Lock()
	defer c.localMu.Unlock()
	if c.localBytes+len(blob) > maxLocalBytes {
		clear(c.local)
		c.localBytes = 0
	}
	c.local[key] = blob
	c.localBytes += len(blob)
}

// data returns t's export data, reading it back from the CAS if it was
// persisted.
func (c *Cache) data(ctx context.Context, t *task) ([]byte, error) {
	if t.res.err != nil {
		return nil, t.res.err
	}
	written := t.res.data
	if t.res.export != nil {
		var err error
		if written, err = t.res.export(); err != nil {
			return nil, err
		}
	}
	if written != nil {
		return written, nil
	}
	blob, ok, err := c.cas.Get(ctx, t.n.key)
	if err != nil {
		return nil, fmt.Errorf("depexport: read export data for %s: %w", t.n.pkgPath, err)
	}
	if !ok {
		return nil, fmt.Errorf("depexport: export data for %s disappeared from the cache", t.n.pkgPath)
	}
	return blob, nil
}

// depImporter resolves one check's imports from the export data of the
// tasks it waited on.
type depImporter struct {
	c       *Cache
	ctx     context.Context
	decoded *decoded
	deps    map[string]*task
	// shared says that other checks use decoded, which then takes no
	// stand-in; needsOwnSet that this check asked for one.
	shared      bool
	needsOwnSet bool

	incomplete bool   // some import was itself incomplete or unresolvable
	failure    string // the first unresolvable import, "" if none
}

// Import implements types.Importer.
func (imp *depImporter) Import(path string) (*types.Package, error) {
	return imp.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom. An import that cannot be
// resolved degrades to a placeholder rather than failing the check.
func (imp *depImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	if path == unsafePath {
		return types.Unsafe, nil
	}
	t, ok := imp.deps[path]
	if !ok {
		// A standard library package's vendored imports are only known
		// under their GOROOT "vendor/" path.
		t, ok = imp.deps["vendor/"+path]
	}
	if !ok {
		return imp.placeholder(path, errors.New("not known to the import graph"))
	}
	imp.incomplete = imp.incomplete || !t.res.complete
	if pkg, ok := imp.decoded.cache.Lookup(t.n.pkgPath); ok {
		return pkg, nil
	}
	data, err := imp.c.data(imp.ctx, t)
	if err != nil {
		return imp.placeholder(t.n.pkgPath, err)
	}
	pkg, err := typecheck.ReadExport(data, imp.decoded.fset, t.n.pkgPath, imp.decoded.cache)
	if err != nil {
		return imp.placeholder(t.n.pkgPath, err)
	}
	return pkg, nil
}

// placeholder stands in for the unresolvable path. It goes through the same
// decode map as every real import, so a dependency's export data that also
// references path resolves to this very instance.
func (imp *depImporter) placeholder(path string, cause error) (*types.Package, error) {
	if imp.shared {
		imp.needsOwnSet = true
		return nil, fmt.Errorf("depexport: no export data for %s: %w", path, cause)
	}
	imp.incomplete = true
	if imp.failure == "" {
		imp.failure = fmt.Sprintf("could not resolve import %q: %v", path, cause)
	}
	blob, err := typecheck.WriteExport(depcheck.NewPlaceholder(path), imp.decoded.fset)
	if err != nil {
		return nil, fmt.Errorf("depexport: placeholder for %s: %w", path, err)
	}
	return typecheck.ReadExport(blob, imp.decoded.fset, path, imp.decoded.cache)
}
