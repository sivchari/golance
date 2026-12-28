package server

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/symbols"
)

// symbolSearch is what workspace/symbol searches: one index for all the
// sessions of one connection.
type symbolSearch struct {
	// index is nil until the first search, and then stays.
	index atomic.Pointer[symbols.Index]
	mu    sync.Mutex
	// snaps are the import graphs index lists the files of.
	snaps []*graph.Snapshot
	// writes waits for the symbols of dependencies being written to the cache.
	writes sync.WaitGroup
}

// symbolIndex returns the index of the packages the sessions' import graphs
// now hold.
func (s *Server) symbolIndex() *symbols.Index {
	search := &s.symbols
	var snaps []*graph.Snapshot
	for _, sess := range s.sessions() {
		if ws := sess.workspace(); ws != nil {
			snaps = append(snaps, ws.snap)
		}
	}
	search.mu.Lock()
	defer search.mu.Unlock()
	index := search.index.Load()
	if index == nil {
		var opts []symbols.Option
		if s.depExportCAS != nil {
			opts = append(opts, symbols.WithCache(symbolCache{s.connection}))
		}
		index = symbols.New(s.overlay.ReadFile, opts...)
		search.index.Store(index)
	}
	if !slices.Equal(snaps, search.snaps) {
		search.snaps = snaps
		index.SetPackages(s.symbolPackages(snaps))
	}
	return index
}

// symbolsChanged reports that the content of path may have changed.
func (s *Server) symbolsChanged(path string) {
	if index := s.symbols.index.Load(); index != nil {
		index.Changed(path)
	}
}

// symbolCache keeps the symbols of dependencies where their export data is
// kept, shared by every workspace and aged out with it.
type symbolCache struct{ s *connection }

// Load implements symbols.Cache.
func (c symbolCache) Load(key uint64) ([]byte, bool) {
	blob, ok, err := c.s.depExportCAS.Get(context.Background(), key)
	if err != nil {
		c.s.logger.Printf("golance: load cached symbols: %v", err)
	}
	return blob, ok
}

// Store implements symbols.Cache, writing in the background. Stop waits for
// it, so that a session ending at once leaves its blobs behind too.
func (c symbolCache) Store(blobs map[uint64][]byte) {
	s := c.s
	s.symbols.writes.Go(func() {
		for key, blob := range blobs {
			if err := s.depExportCAS.Put(key, blob); err != nil {
				s.logger.Printf("golance: cache symbols: %v", err)
				return
			}
		}
	})
}

// symbolKeys returns what tells the symbols.Key of a package of snap, zero for
// one whose files can change. Those of the module cache and of a Go release
// cannot; a package with a file open in the editor is read from there. The
// packages of a module, and those of the release, have one key.
func (s *Server) symbolKeys(snap *graph.Snapshot) func(*graph.Package) uint64 {
	var goroot, release string
	if std, ok := snap.Package("runtime"); ok {
		goroot = filepath.Dir(filepath.Dir(std.Dir))
		release, _ = graph.Release(goroot)
	}
	modCache := s.goEnv()[envGOMODCACHE]
	if dirs := goDirs(); modCache == "" && len(dirs) > 1 {
		modCache = dirs[1]
	}
	return func(pkg *graph.Package) uint64 {
		dir, version := goroot, release
		if release == "" || !graph.Within(goroot, pkg.Dir) {
			if modCache == "" || !graph.Within(modCache, pkg.Dir) {
				return 0
			}
			// A module's directory is the one named for its version.
			for dir, version = pkg.Dir, ""; dir != filepath.Dir(dir) && !strings.Contains(filepath.Base(dir), "@"); {
				dir = filepath.Dir(dir)
			}
		}
		files := slices.Concat(pkg.GoFiles, pkg.TestGoFiles)
		for _, sess := range s.sessions() {
			if slices.ContainsFunc(files, sess.overlay.IsOpen) {
				return 0
			}
		}
		return symbols.Key(dir, version)
	}
}

// symbolPackages lists the packages of snaps, the workspace's first so that a
// file also in a dependency counts as the workspace's.
func (s *Server) symbolPackages(snaps []*graph.Snapshot) []symbols.Package {
	var out []symbols.Package
	for _, workspace := range []bool{true, false} {
		for _, snap := range snaps {
			key := s.symbolKeys(snap)
			for _, path := range slices.Sorted(maps.Keys(snap.Packages)) {
				pkg := snap.Packages[path]
				root := pkg.Root
				if tested, ok := snap.Packages[pkg.ForTest]; ok && !root {
					root = tested.Root
				}
				if root != workspace {
					continue
				}
				p := symbols.Package{
					Path:      pkg.ImportPath,
					Name:      pkg.Name,
					Workspace: root,
					Files:     slices.Concat(pkg.GoFiles, pkg.TestGoFiles),
				}
				if !root {
					p.Key = key(pkg)
				}
				out = append(out, p)
			}
		}
	}
	return out
}
