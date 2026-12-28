package depexport

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sivchari/golance/internal/store"
)

// workspaceSource is implemented by a depcheck.MetadataSource that can tell
// the workspace's own packages from dependencies.
type workspaceSource interface {
	IsWorkspace(pkgPath string) bool
}

// node is one package of an import graph walk, carrying everything its
// export data depends on.
type node struct {
	pkgPath string
	deps    map[string]*node // direct imports the MetadataSource knows, by its own import path
	sources map[string][]byte
	disk    func(path string) ([]byte, error) // reads what sources lacks
	key     uint64
	persist bool // whether this package's export data may be stored under key
	stable  bool // whole closure immutable, so this node can be reused for the Cache's lifetime
	unsaved bool // derived from editor content somewhere in the closure
}

// readFile returns the content of one of n's Go files: the very bytes key
// was computed from when n's directory is mutable.
func (n *node) readFile(path string) ([]byte, error) {
	if data, ok := n.sources[path]; ok {
		return data, nil
	}
	return n.disk(path)
}

func readDisk(path string) ([]byte, error) {
	return os.ReadFile(filepath.Clean(path))
}

// walker builds nodes over one view of the import graph: a mutable package's
// files are read at most once per walker, so every key it computes describes
// one consistent state of the disk. Not safe for concurrent use.
type walker struct {
	c        *Cache
	nodes    map[string]*node
	visiting map[string]bool
}

func (c *Cache) newWalker() *walker {
	return &walker{c: c, nodes: make(map[string]*node), visiting: make(map[string]bool)}
}

// node returns pkgPath's node, or nil if the MetadataSource does not know
// pkgPath or pkgPath is part of an import cycle still being walked.
//
// The key covers the toolchain, the build flags, the package's directory and
// file names, the content of those files unless the directory is immutable
// (see Cache.immutable), and the key of every direct import — and so,
// transitively, of the whole closure. Export data embeds the declarations it
// references from dependencies, so two workspaces selecting different
// versions of a dependency must not share a dependent's blob.
func (w *walker) node(pkgPath string) *node {
	if n, ok := w.nodes[pkgPath]; ok {
		return n
	}
	if n, ok := w.c.stableNode(pkgPath); ok {
		w.nodes[pkgPath] = n
		return n
	}
	if w.visiting[pkgPath] {
		return nil
	}
	dir, goFiles, imports, ok := w.c.meta.Package(pkgPath)
	if !ok {
		return nil
	}
	w.visiting[pkgPath] = true
	defer delete(w.visiting, pkgPath)

	immutable := w.c.immutable(dir)
	n := &node{pkgPath: pkgPath, deps: make(map[string]*node, len(imports)), stable: immutable, disk: w.c.read}
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s\x00%s\x00", schemaVersion, w.c.goVersion, w.c.buildFP, pkgPath, dir)
	readable := w.hashFiles(h, n, goFiles, immutable)

	sorted := slices.Sorted(slices.Values(imports))
	for _, imp := range sorted {
		if imp == unsafePath {
			continue
		}
		dep := w.node(imp)
		if dep == nil {
			_, _ = fmt.Fprintf(h, "missing\x00%s\x00", imp)
			n.stable = false
			continue
		}
		n.deps[imp] = dep
		n.stable = n.stable && dep.stable
		n.unsaved = n.unsaved || dep.unsaved
		_, _ = fmt.Fprintf(h, "import\x00%s\x00", imp)
		_, _ = h.Write(binary.LittleEndian.AppendUint64(nil, dep.key))
	}

	n.key = h.Sum64()
	n.persist = readable && !n.unsaved && (immutable || w.isDependency(pkgPath))
	w.nodes[pkgPath] = n
	if n.stable {
		w.c.putStableNode(n)
	}
	return n
}

// hashFiles folds goFiles into h, keeping the content of a mutable
// package's files on n. It reports false if any file could not be read.
func (w *walker) hashFiles(h io.Writer, n *node, goFiles []string, immutable bool) bool {
	readable := true
	for _, path := range goFiles {
		_, _ = fmt.Fprintf(h, "file\x00%s\x00", filepath.Base(path))
		if immutable {
			continue
		}
		f, err := w.read(n, path)
		if err != nil {
			readable = false
			continue
		}
		if n.sources == nil {
			n.sources = make(map[string][]byte, len(goFiles))
		}
		n.sources[path] = f.data
		_, _ = h.Write(f.sum[:])
	}
	return readable
}

// read returns the content of a mutable package's file, preferring unsaved
// editor content and marking n when it does.
func (w *walker) read(n *node, path string) (fileContent, error) {
	f, err := w.c.content(path)
	if w.c.unsaved != nil {
		if buf, ok := w.c.unsaved(path); ok && (err != nil || !bytes.Equal(buf, f.data)) {
			n.unsaved = true
			f, err = fileContent{data: slices.Clone(buf), sum: sha256.Sum256(buf)}, nil
		}
	}
	return f, err
}

// fileContent is what a file of a mutable directory held, and the state it had
// on disk before that was read.
type fileContent struct {
	modTime time.Time
	size    int64
	data    []byte
	sum     [sha256.Size]byte
}

// content returns what path holds, reading it again only if its modification
// time or size has changed. Every resolution walks a whole import closure,
// whose mutable part can be large: the standard library of a GOROOT built from
// source, or modules replaced by directories.
func (c *Cache) content(path string) (fileContent, error) {
	// Stat first, so that a write made while reading is noticed next time.
	info, statErr := os.Stat(path)
	if v, ok := c.files.Load(path); ok && statErr == nil {
		if f, ok := v.(fileContent); ok && f.size == info.Size() && f.modTime.Equal(info.ModTime()) {
			return f, nil
		}
	}
	data, err := c.read(path)
	if err != nil {
		return fileContent{}, err
	}
	f := fileContent{data: data, sum: sha256.Sum256(data)}
	if statErr == nil && time.Since(info.ModTime()) >= store.ModTimeCutoff {
		f.modTime, f.size = info.ModTime(), info.Size()
		c.files.Store(path, f)
	}
	return f, nil
}

// isDependency reports whether the MetadataSource positively identifies
// pkgPath as a dependency. A mutable-directory dependency (a local replace
// target) is safe to persist because its key covers its content; a workspace
// package changes with every edit and is served by the facts index instead.
func (w *walker) isDependency(pkgPath string) bool {
	ws, ok := w.c.meta.(workspaceSource)
	return ok && !ws.IsWorkspace(pkgPath)
}

func (c *Cache) stableNode(pkgPath string) (*node, bool) {
	c.stableMu.Lock()
	defer c.stableMu.Unlock()
	n, ok := c.stable[pkgPath]
	return n, ok
}

func (c *Cache) putStableNode(n *node) {
	c.stableMu.Lock()
	defer c.stableMu.Unlock()
	c.stable[n.pkgPath] = n
}
