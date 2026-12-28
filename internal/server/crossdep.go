package server

// This file keeps a session current with packages of other modules that it
// depends on from a mutable directory, such as the root module's packages in
// a nested module that replaces it: their content, saved or not, changes
// under the session without any of its own files changing.

import (
	"crypto/sha256"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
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

// preloadLocalDeps loads the current form of every dependency in pkgPath's
// import closure that lives in a mutable directory, before pkgPath's export
// data is decoded from the facts index. That data embeds the declarations it
// was built against and is reused whether or not such a dependency has changed
// since (see index.PackageExportChanged); a package already loaded takes
// precedence over the embedded copy.
func (ei *engineImporter) preloadLocalDeps(pkgPath string, imp types.Importer) {
	snap := ei.graphSrc.Snapshot()
	local := ei.local.of(snap)
	if len(local) == 0 {
		return
	}
	seen := map[string]bool{pkgPath: true}
	queue := []string{pkgPath}
	var load []string
	for len(queue) > 0 {
		pkg, ok := snap.Package(queue[0])
		queue = queue[1:]
		if !ok {
			continue
		}
		for _, next := range pkg.Imports {
			if seen[next] {
				continue
			}
			seen[next] = true
			queue = append(queue, next)
			if local[next] {
				load = append(load, next)
			}
		}
	}
	slices.Sort(load)
	for _, path := range load {
		// A dependency that cannot be loaded is reported by the check that
		// imports it.
		_, _ = imp.Import(path)
	}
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
		if pkg.Root || pkg.ForTest != "" || len(pkg.GoFiles) == 0 || isVendored(pkg.Dir) {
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

// depsInMutableDirs returns ws's dependencies living in mutable directories.
func (ws *workspace) depsInMutableDirs() map[string]bool {
	var l localDeps
	return l.of(ws.snap)
}
