package depexport

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"log"
	"sync"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

const unsafePath = "unsafe"

// maxDecodedBytes is the export data a decode state may have decoded before
// it is dropped rather than reused. A larger budget saves decoding CPU and
// keeps that much more resident per parallel check.
const maxDecodedBytes = 8 << 20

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
	data     []byte
	complete bool
	err      error
}

type task struct {
	n    *node
	done chan struct{}
	res  buildResult // valid once done is closed
}

// builder schedules the packages of one resolution bottom-up: each runs once
// all of its imports have their export data.
type builder struct {
	c     *Cache
	tasks map[*node]*task // only touched by the scheduling goroutine

	mu   sync.Mutex
	idle []*decoded
}

// decoded is the dependency packages some checks of one resolution have
// decoded. One check at a time uses it, and the next reuses it, so a package
// imported throughout a closure is not decoded once per importer. It never
// outlives its builder: only there does a path mean one version of a package.
type decoded struct {
	fset  *token.FileSet
	cache *typecheck.Cache
}

func (b *builder) takeDecoded() *decoded {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := len(b.idle); n > 0 {
		d := b.idle[n-1]
		b.idle = b.idle[:n-1]
		return d
	}
	return &decoded{fset: token.NewFileSet(), cache: typecheck.NewCache()}
}

func (b *builder) putDecoded(d *decoded) {
	if d.cache.Bytes() > maxDecodedBytes {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.idle = append(b.idle, d)
}

func (c *Cache) newBuilder() *builder {
	return &builder{c: c, tasks: make(map[*node]*task)}
}

// schedule returns n's task, starting it (and, first, its imports' tasks)
// unless n's export data is already persisted.
func (b *builder) schedule(ctx context.Context, n *node) *task {
	if t, ok := b.tasks[n]; ok {
		return t
	}
	t := &task{n: n, done: make(chan struct{})}
	b.tasks[n] = t
	if res, ok := b.c.held(n); ok {
		t.res = res
		close(t.done)
		return t
	}
	deps := make(map[string]*task, len(n.deps))
	for path, dep := range n.deps {
		deps[path] = b.schedule(ctx, dep)
	}
	go func() {
		defer close(t.done)
		t.res = b.run(ctx, n, deps)
	}()
	return t
}

// run waits for deps and a free slot, then builds n. Concurrent resolutions
// reaching the same key share one build.
func (b *builder) run(ctx context.Context, n *node, deps map[string]*task) buildResult {
	c := b.c
	for _, d := range deps {
		select {
		case <-d.done:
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

// build type-checks n against its imports' export data and persists the
// result when it is complete and n allows it. Every import is decoded into
// one map, used by this check alone while it runs, so package identity cannot
// split.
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
	d := b.takeDecoded()
	imp := &depImporter{c: c, ctx: ctx, decoded: d, deps: deps}
	pkg, firstErr, err := c.provider.CheckDecls(ctx, n.pkgPath, d.fset, imp, n.readFile)
	if err != nil {
		return buildResult{}, fmt.Errorf("depexport: check %s: %w", n.pkgPath, err)
	}
	if firstErr == "" {
		firstErr = imp.failure
	}
	blob, err := encode(pkg, d.fset, firstErr)
	if err != nil {
		return buildResult{}, err
	}
	if !imp.incomplete {
		// A degraded import may have left placeholders behind, which a
		// later check must not inherit.
		b.putDecoded(d)
	}
	// Incomplete results are correct for the caller at hand but may not be
	// for the next one (see the package doc), so they are never persisted.
	res := buildResult{data: blob, complete: firstErr == "" && !imp.incomplete}
	if !res.complete {
		e := c.memoize(n.pkgPath, memoEntry{data: blob, ok: true})
		return buildResult{data: e.data, complete: e.complete}, nil
	}
	if !n.persist {
		c.hold(n.key, blob)
		return res, nil
	}
	if err := c.cas.Put(n.key, blob); err != nil {
		log.Printf("depexport: persist export data for %s: %v", n.pkgPath, err)
		return res, nil
	}
	res.data = nil
	return res, nil
}

// held returns n's export data if it has already been produced: persisted in
// the CAS, or, for a package never persisted, still in memory. Both are
// addressed by n.key, which covers everything the data depends on, so neither
// can be stale.
func (c *Cache) held(n *node) (buildResult, bool) {
	if n.persist {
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
	if t.res.data != nil {
		return t.res.data, nil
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
