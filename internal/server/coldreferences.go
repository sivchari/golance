package server

// This file answers references while the index is being built, as the index
// will: from the facts of the few packages that can name the declaration,
// which are type-checked for it.

import (
	"bytes"
	"cmp"
	"context"
	"go/build"
	"go/scanner"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// maxColdReferenceDirs bounds the packages checked to answer references ahead
// of the index; a name in more of them is left to the index.
const maxColdReferenceDirs = 16

// maxColdDependencyReferenceDirs bounds the workspace importers checked for a
// package-level symbol declared outside the workspace.
const maxColdDependencyReferenceDirs = 24

// Dependency fields can be selected by transitive importers. Bound both the
// number of packages and the number of files sent to the checker.
const (
	maxColdDependencyFieldDirs  = 80
	maxColdDependencyFieldFiles = 256
)

// coldReferences answers references while the index is being built. ok is
// false where the index has to answer: for methods, for a name too widely
// used, for what is not local after a change, and whenever a check might be
// incomplete.
func (s *Server) coldReferences(ctx context.Context, u uri.URI, pos protocol.Position, includeDecl bool) (locs []xref.Location, ok bool) {
	ws, obj, ok := s.coldReferenceTarget(ctx, u, pos)
	if !ok {
		return nil, false
	}
	path := u.FsPath()
	files, dependency, ok := s.coldReferenceFiles(ws, path, obj)
	if !ok {
		return nil, false
	}
	dependencyField := dependency && isField(obj)
	facts, ok := s.coldFacts(ctx, ws, files, dependencyField)
	if !ok || dependencyField && s.idx.Load() != nil {
		return nil, false
	}
	line, col, ok := s.xrefPosition(path, pos)
	if !ok {
		return nil, false
	}
	ctx = xref.WithUnsaved(ctx, func() *xref.Unsaved { return facts })
	var opts []xref.Option
	if dependency {
		opts = append(opts, xref.WithDependencies(ws.depProvider))
	}
	locs, err := s.referenceLocations(ctx, xref.NewUnindexed(ws.snap, opts...), path, line, col, includeDecl)
	// The index says why there is none.
	return locs, err == nil && len(locs) > 0
}

// coldReferenceTarget returns the declaration at pos of a file of the
// workspace, if references to it are to be answered ahead of the index: a
// package-level one, a local one or a field.
func (s *Server) coldReferenceTarget(ctx context.Context, u uri.URI, pos protocol.Position) (*workspace, types.Object, bool) {
	// A request may arrive before the workspace is loaded, and an index about
	// to be opened from disk answers soon enough.
	if ws := s.waitWorkspace(ctx); ws == nil || ws.depCache.cold == nil {
		return nil, nil, false
	}
	// Imports edited before the load can replace the first workspace.
	ws, _, err := s.view(ctx, needOpened)
	if err != nil || !s.answeringCold() || (s.set != nil && !s.set.single()) {
		return nil, nil, false
	}
	cf := s.identifierInFile(ctx, u, pos)
	if !cf.ok || s.idx.Load() != nil || cf.cp.Partial() {
		return nil, nil, false
	}
	obj, err := langfeat.ObjectAt(cf.cp, cf.path, cf.offset)
	if err != nil || !isPackageLevel(obj) && !isLocal(obj) && !isField(obj) {
		return nil, nil, false
	}
	// The index holds only the workspace's own files.
	in, found := ws.snap.Package(ws.snap.PackageOfDir(filepath.Dir(cf.path)))
	return ws, obj, found && in.Root
}

// isPackageLevel reports whether obj is declared in its package's scope.
func isPackageLevel(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

// isField reports whether obj is a struct field.
func isField(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && v.IsField() && v.Pkg() != nil
}

// isLocal reports whether obj is declared inside a function or a type's
// declaration, so that nothing outside its file can name it.
func isLocal(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Label:
		return true
	case *types.Var:
		if o.IsField() {
			return false
		}
	case *types.Const, *types.TypeName:
	default:
		return false
	}
	return obj.Pkg() != nil && obj.Parent() != nil && obj.Parent() != obj.Pkg().Scope()
}

// coldReferenceFiles returns the workspace files whose packages can refer to obj.
// The dependency flag means the declaring package also needs a separate check.
func (s *Server) coldReferenceFiles(ws *workspace, file string, obj types.Object) (files []string, dependency, ok bool) {
	if isLocal(obj) {
		return []string{file}, false, true
	}
	// The build reads the files of a package once, so after a change on disk a
	// check of an importer may be against what is no longer there. An unsaved
	// change drops what was checked before it, see recheckImporters.
	if s.status.stale() != nil {
		return nil, false, false
	}
	pkgPath := obj.Pkg().Path()
	pkg, found := ws.snap.Package(pkgPath)
	if !found {
		return nil, false, false
	}
	if !pkg.Root {
		if ws.depProvider == nil || ws.snap.IsExternalTestOfRoot(pkg) || !obj.Exported() {
			return nil, false, false
		}
		if isField(obj) {
			limits := coldReferenceLimits{dirs: maxColdDependencyFieldDirs, files: maxColdDependencyFieldFiles, wholeIdent: true}
			files, ok := s.filesNaming(ws, ws.snap.ClosureUnits(pkgPath), obj.Name(), limits)
			return files, true, ok
		}
		if !isPackageLevel(obj) {
			return nil, false, false
		}
		files, ok := s.filesNaming(ws, ws.snap.Importers(pkgPath), obj.Name(), coldReferenceLimits{dirs: maxColdDependencyReferenceDirs})
		return files, true, ok
	}
	var paths []string
	// Every package reaching the declaring one can select an exported field.
	if isField(obj) && obj.Exported() {
		paths = ws.snap.ClosureUnits(pkgPath)
	} else {
		paths = append([]string{pkgPath}, ws.snap.Importers(pkgPath)...)
	}
	files, ok = s.filesNaming(ws, paths, obj.Name(), coldReferenceLimits{dirs: maxColdReferenceDirs})
	return files, false, ok
}

type coldReferenceLimits struct {
	dirs, files int
	wholeIdent  bool
}

// filesNaming returns the files mentioning name among those of the workspace's
// packages of pkgPaths, or ok=false if the candidates exceed the limits.
func (s *Server) filesNaming(ws *workspace, pkgPaths []string, name string, limits coldReferenceLimits) (files []string, ok bool) {
	dirs := make(map[string]bool)
	for _, path := range pkgPaths {
		// An external test package is no Root, though the workspace's.
		if pkg, found := ws.snap.Package(path); found && (pkg.Root || ws.snap.IsExternalTestOfRoot(pkg)) {
			dirs[pkg.Dir] = true
		}
	}
	buildContext := ws.snap.BuildContext()
	open := s.openFiles()
	matched := 0
	for dir := range dirs {
		found, err := s.filesContaining(&buildContext, dir, open, name, limits.wholeIdent)
		if err != nil {
			return nil, false
		}
		if len(found) == 0 {
			continue
		}
		matched++
		if matched > limits.dirs || limits.files > 0 && len(files)+len(found) > limits.files {
			return nil, false
		}
		files = append(files, found...)
	}
	return files, true
}

// filesContaining returns the Go files of dir that build under buildContext and
// contain name, as the editor has those among open.
func (s *Server) filesContaining(buildContext *build.Context, dir string, open []string, name string, wholeIdent bool) ([]string, error) {
	candidates := slices.DeleteFunc(slices.Clone(open), func(path string) bool { return filepath.Dir(path) != dir })
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		candidates = append(candidates, filepath.Join(dir, e.Name()))
	}
	slices.Sort(candidates)
	needle := []byte(name)
	var files []string
	for _, path := range slices.Compact(candidates) {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		text, _, _, isOpen := s.overlay.Get(uri.File(path))
		if isOpen {
			if !graph.Matches(buildContext, path, func(string) ([]byte, error) { return text, nil }) {
				continue
			}
		} else {
			if match, err := buildContext.MatchFile(dir, filepath.Base(path)); err == nil && !match {
				continue
			}
			if text, err = diskReadFile(path); err != nil {
				return nil, err
			}
		}
		if bytes.Contains(text, needle) && (!wholeIdent || containsGoIdentifier(text, name)) {
			files = append(files, path)
		}
	}
	return files, nil
}

// containsGoIdentifier reports whether text contains name as an identifier.
// Keep the candidate if a lexical error could hide a reference.
func containsGoIdentifier(text []byte, name string) bool {
	var scan scanner.Scanner
	file := token.NewFileSet().AddFile("", -1, len(text))
	scan.Init(file, text, nil, 0)
	for scan.ErrorCount == 0 {
		_, tok, lit := scan.Scan()
		if tok == token.IDENT && lit == name {
			return true
		}
		if tok == token.EOF {
			break
		}
	}
	return scan.ErrorCount != 0
}

// coldFacts returns the facts of the packages of files, as the index records
// them. For dependency fields, it stops waiting for checks if one fails or the
// index arrives.
func (s *Server) coldFacts(ctx context.Context, ws *workspace, files []string, dependencyField bool) (*xref.Unsaved, bool) {
	var (
		mu         sync.Mutex
		taken      = make(map[*check.CheckedPackage]bool)
		units      = make(map[uint64]*xref.UnsavedUnit)
		incomplete atomic.Bool
	)
	var stop context.CancelFunc
	if dependencyField {
		ctx, stop = context.WithCancel(ctx)
		defer stop()
	}
	failed := func() {
		incomplete.Store(true)
		if stop != nil {
			stop()
		}
	}
	fanOut(ctx, len(files), func(i int) {
		if stop != nil && s.idx.Load() != nil {
			stop()
			return
		}
		cp, err := ws.rootFallback.Get(ctx, files[i])
		if err != nil || cp.Partial() {
			failed()
			return
		}
		mu.Lock()
		done := taken[cp]
		taken[cp] = true
		mu.Unlock()
		if done {
			return
		}
		unit := s.writeUnsaved(ctx, ws, unsavedCheck{cp: cp, u: cmp.Or(s.keptUnsaved(cp), new(unsavedUnit))}, nil)
		if unit == noFacts() {
			failed()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		units[store.Hash(check.ImportPath(cp.PkgPath()))] = unit.facts
	})
	if incomplete.Load() || ctx.Err() != nil {
		return nil, false
	}
	// Built ahead of the query rather than as it reads them: any package may
	// leave the answer to the index.
	return xref.NewUnsaved(slices.Collect(maps.Keys(units)), func(hashes []uint64) []*xref.UnsavedUnit {
		facts := make([]*xref.UnsavedUnit, len(hashes))
		for i, hash := range hashes {
			facts[i] = units[hash]
		}
		return facts
	}, nil), true
}
