package server

// This file answers for the open files while the index is being built: their
// imports are resolved from declaration-only checks of their own closures,
// rather than waiting for the whole workspace to be indexed.

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/sivchari/golance/internal/depexport"
)

// coldImports hands out the closure that checks import from while an index
// build is under way. A nil one hands out none.
type coldImports struct {
	exports *depexport.Cache
	// building reports that an index build is under way.
	building func() bool

	mu      sync.Mutex
	closure *depexport.Closure
}

// current returns the closure to import from, or nil if none should be used.
func (c *coldImports) current() *depexport.Closure {
	if c == nil || !c.building() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closure == nil {
		// Not canceled when dropped: a check already waiting on it gets its
		// answer, and what it builds is bounded by the closures asked for.
		c.closure = c.exports.NewClosure(context.Background())
	}
	return c.closure
}

// drop forgets the closure, whose packages may no longer be what is on disk or
// no longer be needed.
func (c *coldImports) drop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closure = nil
	c.mu.Unlock()
}

// changed forgets the closure if it has read pkgPath, whose declarations in the
// editor have changed. A closure that has not stays: the checks of the edited
// package go on importing from it.
func (c *coldImports) changed(pkgPath string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	closure := c.closure
	c.mu.Unlock()
	// Not under c.mu: the closure holds its own lock while it reads files.
	if closure == nil || !closure.Read(pkgPath) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closure == closure {
		c.closure = nil
	}
}

// answeringCold reports whether an index is being built where there was none.
func (s *Server) answeringCold() bool {
	return s.status.state() == indexBuilding && s.idx.Load() == nil
}

// buildOpenClosures checks what the open files' packages import, ahead of an
// index build: they have the processors to themselves this way, and the
// indexer finds their dependencies already persisted.
func (s *Server) buildOpenClosures(ctx context.Context) {
	ws := s.workspace()
	if ws == nil {
		return
	}
	closure := ws.depCache.cold.current()
	if closure == nil {
		return
	}
	var paths []string
	for _, file := range s.openFiles() {
		pkg, ok := ws.snap.Package(ws.snap.PackageOfDir(filepath.Dir(file)))
		if !ok {
			continue
		}
		paths = append(paths, pkg.Imports...)
		paths = append(paths, pkg.TestImports...)
	}
	// The one error is ctx ending, which the build that follows sees too.
	_ = closure.Start(paths)(ctx)
}
