package index

import (
	"hash/fnv"
	"sync"

	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
)

// localDeps hashes what identifies the dependencies outside the workspace: the
// directory, which names the version, of one in GOROOT or the module cache,
// and the content of one in a mutable directory, such as a module replaced by
// a local directory. A unit key has to cover both, as such a package has no
// unit of its own whose export hash could stand for it.
//
// A localDeps serves one Build, ReindexPackages or CompareStale run, and hashes each
// package at most once in it.
type localDeps struct {
	// read reads the files hashed, nil for the disk. A run that also checks
	// against them sets the reader its export data comes from (see
	// newDepReader).
	read FileReader

	mu     sync.Mutex
	hashes map[string]uint64
}

// entries returns the key contributions of pkg's direct imports, leaving out
// the workspace packages directDepImports covers.
func (l *localDeps) entries(snap *graph.Snapshot, pkg *graph.Package, buildFlagsFP, root string, relative bool) []depExportEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hashes == nil {
		l.hashes = make(map[string]uint64)
	}

	var out []depExportEntry
	for _, imports := range [][]string{pkg.Imports, pkg.TestImports} {
		for _, imp := range imports {
			if d, ok := snap.Packages[imp]; !ok || d.Root && len(d.GoFiles) > 0 {
				continue
			}
			if h := l.hash(snap, imp, buildFlagsFP, root, relative); h != 0 {
				out = append(out, depExportEntry{path: imp, exportHash: h})
			}
		}
	}
	return out
}

// hash returns a hash of the directories and mutable content in path's import
// closure, path included, or 0 if there is none. l.mu must be held.
func (l *localDeps) hash(snap *graph.Snapshot, path, buildFlagsFP, root string, relative bool) uint64 {
	if h, ok := l.hashes[path]; ok {
		return h
	}
	l.hashes[path] = 0 // ends an import cycle, which only a broken graph has
	pkg, ok := snap.Packages[path]
	if !ok {
		return 0
	}

	var imports []depExportEntry
	for _, imp := range pkg.Imports {
		if h := l.hash(snap, imp, buildFlagsFP, root, relative); h != 0 {
			imports = append(imports, depExportEntry{path: imp, exportHash: h})
		}
	}
	var own uint64
	switch {
	case immutableDir(pkg.Dir):
		own = stringHash(pkg.Dir)
	case len(pkg.GoFiles) > 0:
		h, err := contentHash(pkg.GoFiles, buildFlagsFP, l.reader(), root, relative)
		if err != nil {
			// A file gone since the graph was loaded: a value no readable
			// content has, so that importers count as changed.
			h = stringHash(err.Error())
		}
		own = h
	}
	if own == 0 && len(imports) == 0 {
		return 0
	}
	h := computeUnitKey(own, imports)
	l.hashes[path] = h
	return h
}

func (l *localDeps) reader() FileReader {
	if l.read == nil {
		return readFileDisk
	}
	return l.read
}

func stringHash(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// immutableDir is depexport.Immutable, replaced by tests that simulate a
// module cache.
var immutableDir = depexport.Immutable
