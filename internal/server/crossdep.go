package server

// This file keeps a session current with packages of other modules that it
// depends on from a mutable directory, such as the root module's packages in
// a nested module that replaces it: their content, saved or not, changes
// under the session without any of its own files changing.

import (
	"crypto/sha256"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// diskReadFile reads path's on-disk content directly, bypassing the overlay.
// Documents in an LSP session are always addressed by a client-provided URI
// naming a file the client itself is editing, the same trust boundary
// os.ReadFile-based file reading elsewhere in this server (and in
// overlay.Overlay.ReadFile) already relies on.
func diskReadFile(path string) ([]byte, error) {
	return os.ReadFile(filepath.Clean(path))
}

// differsFromDisk reports whether hash, an open buffer's, differs from path's
// saved content.
func differsFromDisk(path string, hash [sha256.Size]byte) bool {
	disk, err := diskReadFile(path)
	return err != nil || sha256.Sum256(disk) != hash
}

// unsavedContent is the depexport.Cache.PreferUnsaved source of s.
func (s *Server) unsavedContent(path string) ([]byte, bool) {
	text, _, _, open := s.overlay.Get(uri.File(path))
	return text, open
}

// propagate tells every session that path's content changed. That includes the
// one path belongs to: a file of its own dependencies, such as one of the
// standard library of a tree built from source, has no other to tell it.
func (s *Server) propagate(path string) {
	dir := filepath.Dir(path)
	for _, sess := range s.sessions() {
		sess.dependencyChanged(dir)
	}
}

// dependencyChanged discards what s derived from the package in dir, if that
// is a dependency of s, and rechecks the open files importing it.
func (s *Server) dependencyChanged(dir string) {
	ws := s.workspace()
	if ws == nil {
		return
	}
	pkgPath := ws.snap.PackageOfDir(dir)
	if pkg, ok := ws.snap.Package(pkgPath); !ok || pkg.Root {
		return
	}
	// Before what is derived from it is discarded, and so built again.
	s.status.dependencyChanged(pkgPath)
	paths := ws.snap.ClosureUnits(pkgPath)
	s.discardDerived(ws, paths)
	if idx := s.idx.Load(); idx != nil {
		idx.resolver.Invalidate(paths)
	}
}

// discardDerived discards what was type-checked from paths, a changed package
// and its importers, and rechecks the open files among them.
func (s *Server) discardDerived(ws *workspace, paths []string) {
	ws.depCache.invalidate(paths)
	dirs := closureDirs(ws, paths)
	ws.rootFallback.Forget(dirs)
	s.analyzers.dependenciesChanged(dirs)
	ws.engine.InvalidateDependency(dirs)
}

// preloadLocalDeps loads the current form of every dependency in a mutable
// directory that data, the export data of pkgPath in the facts index, embeds
// declarations of and that may have changed since it was recorded. It is to be
// called before data is decoded: data was built against those declarations as
// they were and is reused whether or not they have changed since (see
// index.PackageExportChanged), and a package already loaded takes precedence
// over the embedded copy.
//
// Loading one that has not changed would cost a read of its files for nothing:
// a workspace that vendors its dependencies embeds hundreds.
func (ei *engineImporter) preloadLocalDeps(data []byte, pkgPath string, imp types.Importer) {
	changed := ei.changedLocalDeps()
	if len(changed) == 0 {
		return
	}
	// Decoded apart from the cache in use, only to learn what data refers to.
	// Data that cannot be decoded is reported by the decoding that follows.
	pkg, err := typecheck.ReadExport(data, token.NewFileSet(), pkgPath, typecheck.NewCache())
	if err != nil {
		return
	}
	for _, dep := range pkg.Imports() {
		if changed[dep.Path()] {
			// A dependency that cannot be loaded is reported by the check that
			// imports it.
			_, _ = imp.Import(dep.Path())
		}
	}
}

// changedLocalDeps returns the dependencies in mutable directories whose
// declarations may not be those the records embed: they are, or import, a
// package the session was told changed, one written that the index has yet to
// read, or one the editor holds other than the disk does, which a session
// started since was never told of. A write made while no server ran is left to
// the comparison of the index with the files, as for the workspace's own
// packages.
func (ei *engineImporter) changedLocalDeps() map[string]bool {
	snap := ei.graphSrc.Snapshot()
	local := ei.local.of(snap)
	if len(local) == 0 {
		return nil
	}
	behind := ei.pending.changedSinceRead()
	if ei.unsaved != nil {
		for _, path := range ei.unsaved.overlay.OpenFiles() {
			if _, _, hash, ok := ei.unsaved.overlay.Get(uri.File(path)); ok && differsFromDisk(path, hash) {
				behind = append(behind, snap.PackageOfDir(filepath.Dir(path)))
			}
		}
	}
	changed := make(map[string]bool)
	for _, pkgPath := range behind {
		for _, unit := range snap.ClosureUnits(pkgPath) {
			if local[unit] {
				changed[unit] = true
			}
		}
	}
	return changed
}

// localDeps is the set of snap's dependencies in mutable directories.
type localDeps struct {
	mu   sync.Mutex
	snap *graph.Snapshot
	set  map[string]bool
}

func (l *localDeps) of(snap *graph.Snapshot) map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.snap == snap {
		return l.set
	}
	env := snap.LoadOptions().Env
	// The standard library of a tree built from source is edited like any
	// other directory.
	goroot := snap.Toolchain().GOROOT
	_, released := graph.Release(goroot)
	set := make(map[string]bool)
	for path, pkg := range snap.Packages {
		if pkg.Root || pkg.ForTest != "" || len(pkg.GoFiles) == 0 {
			continue
		}
		if isToolchainOrModCache(pkg.Dir, env) && (released || goroot == "" || !graph.Within(goroot, pkg.Dir)) {
			continue
		}
		set[path] = true
	}
	l.snap, l.set = snap, set
	return set
}

// depsInMutableDirs returns ws's dependencies declared by another module living
// in a mutable directory, not those vendored into one of its own.
func (ws *workspace) depsInMutableDirs() map[string]bool {
	var l localDeps
	set := l.of(ws.snap)
	maps.DeleteFunc(set, func(path string, _ bool) bool { return isVendored(ws.snap.Packages[path].Dir) })
	return set
}
