package server

import (
	"context"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

var _ langfeat.DependencyWorkspace = (*actionWorkspace)(nil)

// Dependency implements langfeat.DependencyWorkspace. A package once read is
// kept for the requests after it, and nothing is published for it.
func (w *actionWorkspace) Dependency(ctx context.Context, pkgPath string) (*langfeat.Dependency, error) {
	cp, ok := w.ws.dependencies.get(pkgPath)
	if !ok {
		var err error
		cp, err = w.within(ctx, pkgPath, func(ctx context.Context) (*check.CheckedPackage, error) {
			cp, err := w.readDependency(ctx, pkgPath)
			if err == nil {
				w.ws.dependencies.put(pkgPath, cp)
			}
			return cp, err
		})
		if err != nil {
			return nil, err
		}
	}
	module, goVersion := analysis.ModuleOf(cp.Dir())
	return &langfeat.Dependency{Package: cp, GoVersion: goVersion, Standard: module == "std"}, nil
}

// readDependency returns the package at pkgPath, checked with its function
// bodies.
func (w *actionWorkspace) readDependency(ctx context.Context, pkgPath string) (*check.CheckedPackage, error) {
	dcp, err := w.ws.depProvider.PackageWithBodies(ctx, pkgPath)
	if err != nil {
		return nil, err
	}
	// After evicting a package the dependency checker can hold two instances
	// of it apart, and report errors the package does not have.
	if dcp.Incomplete() {
		return w.recheckDependency(ctx, dcp.Dir())
	}
	// The check parsed the files on disk, so their text is read there too,
	// not from a buffer that may have moved on.
	fset := w.ws.depProvider.FileSet()
	texts := map[string][]byte{}
	for _, f := range dcp.Files() {
		name := fset.PositionFor(f.FileStart, false).Filename
		if texts[name], err = os.ReadFile(filepath.Clean(name)); err != nil {
			return nil, err
		}
	}
	return check.FromSource(dcp.PkgPath(), dcp.Dir(), fset, dcp.Files(), dcp.Types(), dcp.Info(), texts), nil
}

// recheckDependency checks the package in dir as the engine checks those of
// the workspace.
func (w *actionWorkspace) recheckDependency(ctx context.Context, dir string) (*check.CheckedPackage, error) {
	cp, err := w.ws.engine.CheckDetached(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	// The check takes in the package's tests, whose imports a dependency's
	// users need not have.
	outsideTests := slices.DeleteFunc(slices.Clone(cp.TypeErrors()), func(e types.Error) bool {
		return strings.HasSuffix(e.Fset.PositionFor(e.Pos, false).Filename, "_test.go")
	})
	if check.UnresolvedImport(outsideTests) {
		return nil, fmt.Errorf("server: an import of %s is not resolved", cp.PkgPath())
	}
	return cp, nil
}

// CompilesWith implements langfeat.DependencyWorkspace.
func (w *actionWorkspace) CompilesWith(ctx context.Context, cp *check.CheckedPackage, path string, content []byte) (bool, error) {
	return w.ws.engine.CompilesWith(ctx, cp, path, content)
}

// dependencyCacheCap bounds how many dependency packages are kept for code
// actions: those a file calls into are few, and a large one costs megabytes.
const dependencyCacheCap = 8

// dependencyCache holds the dependency packages read latest, by import path.
type dependencyCache struct {
	mu       sync.Mutex
	packages map[string]readPackage
	// order lists the keys, the least recently used first.
	order []string
}

// readPackage is a package and the state of its files when it was read.
type readPackage struct {
	cp    *check.CheckedPackage
	files []readState
}

// readState is what tells that a file or directory is as it was.
type readState struct {
	name     string
	size     int64
	modified time.Time
}

// statesOf returns the state of cp's directory and files, and reports whether
// all of them could be told.
func statesOf(cp *check.CheckedPackage) ([]readState, bool) {
	names := []string{cp.Dir()}
	for _, f := range cp.Files() {
		names = append(names, cp.FileSet().PositionFor(f.FileStart, false).Filename)
	}
	states := make([]readState, len(names))
	for i, name := range names {
		info, err := os.Stat(name)
		if err != nil {
			return nil, false
		}
		states[i] = readState{name: name, size: info.Size(), modified: info.ModTime()}
	}
	return states, true
}

// get returns the package kept for pkgPath, unless its files have changed.
func (c *dependencyCache) get(pkgPath string) (*check.CheckedPackage, bool) {
	c.mu.Lock()
	kept, ok := c.packages[pkgPath]
	if ok {
		c.order = append(slices.DeleteFunc(c.order, func(p string) bool { return p == pkgPath }), pkgPath)
	}
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	now, ok := statesOf(kept.cp)
	if !ok || !slices.Equal(now, kept.files) {
		return nil, false
	}
	return kept.cp, true
}

func (c *dependencyCache) put(pkgPath string, cp *check.CheckedPackage) {
	files, ok := statesOf(cp)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.packages == nil {
		c.packages = map[string]readPackage{}
	}
	if _, ok := c.packages[pkgPath]; !ok {
		if len(c.order) == dependencyCacheCap {
			delete(c.packages, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, pkgPath)
	}
	c.packages[pkgPath] = readPackage{cp: cp, files: files}
}
