package server

// This file answers references while the index is being built, for the
// declarations whose uses are all found in a handful of packages: a
// package-level one can only be named by its own package and by those
// importing it.

import (
	"bytes"
	"context"
	"go/ast"
	"go/build"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/xref"
)

// maxColdReferenceDirs bounds the packages checked to answer references ahead
// of the index; a name in more of them is left to the index.
const maxColdReferenceDirs = 16

// coldReferences answers references to a package-level declaration while the
// index is being built, by type-checking the packages that can name it, and to
// a local one from the check of its file. ok is false where the index has to
// answer: for methods and fields, for a name too widely used, for a
// package-level declaration after a change, and whenever a check might be
// incomplete.
func (s *Server) coldReferences(ctx context.Context, u uri.URI, pos protocol.Position, includeDecl bool) (locs []xref.Location, ok bool) {
	ws, cp, obj, ok := s.coldReferenceTarget(ctx, u, pos)
	if !ok {
		return nil, false
	}
	if isLocal(obj) {
		return localReferences(cp, obj, includeDecl)
	}
	// The build reads the files of a package once, so after a change a check of
	// an importer may be against what is no longer there.
	if changed, _ := s.unsaved.changed(); len(changed) > 0 || s.status.stale() != nil {
		return nil, false
	}
	pkgPath, name := obj.Pkg().Path(), obj.Name()
	if pkg, found := ws.snap.Package(pkgPath); !found || !pkg.Root {
		return nil, false
	}
	files, ok := s.filesNaming(ws, pkgPath, name)
	if !ok {
		return nil, false
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var incomplete atomic.Bool
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, file := range files {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			cp, err := ws.rootFallback.Get(ctx, file)
			if err != nil || cp.Partial() {
				incomplete.Store(true)
				return
			}
			found := usesOf(cp, pkgPath, name, includeDecl)
			mu.Lock()
			defer mu.Unlock()
			locs = append(locs, found...)
		})
	}
	wg.Wait()
	if incomplete.Load() || len(locs) == 0 {
		return nil, false
	}
	return sortedLocations(locs), true
}

// coldReferenceTarget returns the declaration at pos of a file of the
// workspace, and the check it was found in, if references to it are to be
// answered ahead of the index: a package-level or a local one.
func (s *Server) coldReferenceTarget(ctx context.Context, u uri.URI, pos protocol.Position) (*workspace, *check.CheckedPackage, types.Object, bool) {
	// A request may arrive before the workspace is loaded, and an index about
	// to be opened from disk answers soon enough.
	ws := s.waitWorkspace(ctx)
	if ws == nil || ws.depCache.cold == nil {
		return nil, nil, nil, false
	}
	if _, _, err := s.view(ctx, needOpened); err != nil || !s.answeringCold() || (s.set != nil && !s.set.single()) {
		return nil, nil, nil, false
	}
	cf := s.identifierInFile(ctx, u, pos)
	if !cf.ok || s.idx.Load() != nil || cf.cp.Partial() {
		return nil, nil, nil, false
	}
	obj, err := langfeat.ObjectAt(cf.cp, cf.path, cf.offset)
	if err != nil || !isPackageLevel(obj) && !isLocal(obj) {
		return nil, nil, nil, false
	}
	// The index holds only the workspace's own files.
	in, found := ws.snap.Package(ws.snap.PackageOfDir(filepath.Dir(cf.path)))
	return ws, cf.cp, obj, found && in.Root
}

// isPackageLevel reports whether obj is declared in its package's scope.
func isPackageLevel(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

// filesNaming returns the files mentioning name among those of pkgPath and of
// the packages importing it, or ok=false if they are spread over more than
// maxColdReferenceDirs directories.
func (s *Server) filesNaming(ws *workspace, pkgPath, name string) (files []string, ok bool) {
	dirs := make(map[string]bool)
	for _, path := range append([]string{pkgPath}, ws.snap.Importers(pkgPath)...) {
		// An external test package is no Root, though the workspace's.
		if pkg, found := ws.snap.Package(path); found && (pkg.Root || ws.snap.IsExternalTestOfRoot(pkg)) {
			dirs[pkg.Dir] = true
		}
	}
	buildContext := ws.snap.BuildContext()
	open := s.openFiles()
	matched := 0
	for dir := range dirs {
		found, err := s.filesContaining(&buildContext, dir, open, []byte(name))
		if err != nil {
			return nil, false
		}
		if len(found) == 0 {
			continue
		}
		files = append(files, found...)
		matched++
		if matched > maxColdReferenceDirs {
			return nil, false
		}
	}
	return files, true
}

// filesContaining returns the Go files of dir that build under buildContext and
// contain name, as the editor has those among open.
func (s *Server) filesContaining(buildContext *build.Context, dir string, open []string, name []byte) ([]string, error) {
	candidates := slices.DeleteFunc(slices.Clone(open), func(path string) bool { return filepath.Dir(path) != dir })
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		candidates = append(candidates, filepath.Join(dir, e.Name()))
	}
	slices.Sort(candidates)
	var files []string
	for _, path := range slices.Compact(candidates) {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		if match, err := buildContext.MatchFile(dir, filepath.Base(path)); err == nil && !match {
			continue
		}
		text, _, _, isOpen := s.overlay.Get(uri.File(path))
		if !isOpen {
			if text, err = diskReadFile(path); err != nil {
				return nil, err
			}
		}
		if bytes.Contains(text, name) {
			files = append(files, path)
		}
	}
	return files, nil
}

// usesOf returns where cp names the package-level declaration name of pkgPath,
// and where it declares it if includeDecl.
func usesOf(cp *check.CheckedPackage, pkgPath, name string, includeDecl bool) []xref.Location {
	var locs []xref.Location
	add := func(id *ast.Ident, obj types.Object) {
		if !isPackageLevel(obj) || obj.Name() != name || obj.Pkg().Path() != pkgPath {
			return
		}
		if loc, ok := xrefLocation(cp, id); ok {
			locs = append(locs, loc)
		}
	}
	for id, obj := range cp.Info().Uses {
		add(id, obj)
	}
	if includeDecl {
		for id, obj := range cp.Info().Defs {
			add(id, obj)
		}
	}
	return locs
}
