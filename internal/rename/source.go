package rename

import (
	"context"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"hash/maphash"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/sivchari/golance/internal/graph"
)

// Source is a workspace as a rename reads it.
type Source struct {
	// Snapshot is the workspace's package graph.
	Snapshot *graph.Snapshot
	// ReadFile returns a file's content as the editor has it.
	ReadFile func(path string) ([]byte, error)
	// OpenFiles are the open documents, unsaved new files among them.
	OpenFiles []string
	// Importer resolves the packages a rename does not type-check from source.
	Importer types.ImporterFrom
	// Platform, if set, returns an importer of the packages at paths, and all
	// they import, as built under target: what files target admits are checked
	// against where Importer, which holds the snapshot's configuration, cannot
	// answer for them. Without it they are checked against Importer all the
	// same.
	Platform func(ctx context.Context, target *build.Context, paths []string) (types.ImporterFrom, error)
	// Owned reports whether the package at importPath belongs to the
	// workspace, so that a rename may edit it. nil means the snapshot's root
	// packages.
	Owned func(importPath string) bool
	// Cache, if set, carries work over to the next rename of the workspace.
	Cache *Cache
	// GoVersion, if set, returns the Go version of the module enclosing dir,
	// such as "go1.21", which packages there are type-checked with.
	GoVersion func(dir string) string
}

func (s *Source) owned(importPath string) bool {
	if s.Owned != nil {
		return s.Owned(importPath)
	}
	p, ok := s.Snapshot.Package(importPath)
	return ok && p.Root
}

// sourceFile is one Go file of a package directory.
type sourceFile struct {
	path    string
	data    []byte
	clause  string // package clause name
	imports []string
	locals  []string // what each import is named here, "" for by its own name
	// excluded reports whether build constraints keep the file out of the
	// current configuration.
	excluded bool
}

func (f *sourceFile) isTest() bool { return strings.HasSuffix(f.path, "_test.go") }

// dirPackage is a workspace package together with every file of its
// directory.
type dirPackage struct {
	path, name, dir string
	meta            *graph.Package
	files           []*sourceFile
}

// matching returns p's files for which keep holds.
func (p *dirPackage) matching(keep func(*sourceFile) bool) []*sourceFile {
	var out []*sourceFile
	for _, f := range p.files {
		if keep(f) {
			out = append(out, f)
		}
	}
	return out
}

func (p *dirPackage) base() []*sourceFile {
	return p.matching(func(f *sourceFile) bool { return !f.excluded && !f.isTest() && f.clause == p.name })
}

func (p *dirPackage) inTest() []*sourceFile {
	return p.matching(func(f *sourceFile) bool { return !f.excluded && f.isTest() && f.clause == p.name })
}

func (p *dirPackage) externalTest() []*sourceFile {
	return p.matching(func(f *sourceFile) bool { return !f.excluded && f.isTest() && f.clause == p.name+"_test" })
}

// workspace is the files of the owned packages, each directory read when
// first asked for: a rename that stays in its package reads no other.
type workspace struct {
	src *Source
	// dirs maps the directory of every owned package to its import path.
	dirs map[string]string
	open map[string][]string // open documents by directory
	seed maphash.Seed

	// mu guards packages, byDir and importers.
	mu       sync.Mutex
	packages map[string]*dirPackage // those read, by import path
	byDir    map[string]*dirPackage
	// importers maps an import path to the workspace packages importing it
	// from any of their files. It is nil until every package is read.
	importers map[string][]string

	parses *parseMemo
	// last is the program type-checked last and lastKey what it checks. No
	// other is kept: a program is most of what a rename holds.
	last    *program
	lastKey string
}

// scan lists the owned packages.
func scan(src *Source) *workspace {
	if src.Cache == nil {
		src.Cache = &Cache{}
	}
	w := &workspace{
		src:      src,
		dirs:     make(map[string]string),
		open:     make(map[string][]string),
		seed:     src.Cache.hashSeed(),
		packages: make(map[string]*dirPackage),
		byDir:    make(map[string]*dirPackage),
		parses:   newParseMemo(),
	}
	for _, path := range src.OpenFiles {
		w.open[filepath.Dir(path)] = append(w.open[filepath.Dir(path)], path)
	}
	for path, p := range src.Snapshot.Packages {
		// Of two packages of one directory, the one sorting last is found by
		// it.
		if p.ForTest == "" && p.Dir != "" && src.owned(path) && path > w.dirs[p.Dir] {
			w.dirs[p.Dir] = path
		}
	}
	return w
}

// owns reports whether path is a package of the workspace.
func (w *workspace) owns(path string) bool {
	p, ok := w.src.Snapshot.Package(path)
	return ok && p.ForTest == "" && p.Dir != "" && w.src.owned(path)
}

// pkg returns the owned package at path, or nil.
func (w *workspace) pkg(path string) *dirPackage {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.packages[path]; p != nil || !w.owns(path) {
		return p
	}
	p := w.read(path)
	w.add(p)
	return p
}

// packageIn returns the owned package of the directory dir, or nil.
func (w *workspace) packageIn(dir string) *dirPackage {
	path, ok := w.dirs[dir]
	if !ok {
		return nil
	}
	return w.pkg(path)
}

func (w *workspace) read(path string) *dirPackage {
	meta := w.src.Snapshot.Packages[path]
	p := &dirPackage{path: path, name: meta.Name, dir: meta.Dir, meta: meta}
	p.files = readDir(w.src, w.seed, meta, w.open[meta.Dir])
	// The tests of a package owned only for another module's sake may import
	// what this session never loads; the session it is root in reads them.
	if !meta.Root {
		p.files = slices.DeleteFunc(p.files, (*sourceFile).isTest)
	}
	if p.name == "" {
		p.name = guessName(p.files)
	}
	return p
}

func (w *workspace) add(p *dirPackage) {
	w.packages[p.path] = p
	if w.dirs[p.dir] == p.path {
		w.byDir[p.dir] = p
	}
}

// all returns every owned package, and by import path those importing it.
func (w *workspace) all() (packages map[string]*dirPackage, importers map[string][]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.importers != nil {
		return w.packages, w.importers
	}
	var paths []string
	for path := range w.src.Snapshot.Packages {
		if w.owns(path) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	read := make([]*dirPackage, len(paths))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 2*runtime.GOMAXPROCS(0))
	for i, path := range paths {
		if read[i] = w.packages[path]; read[i] != nil {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			read[i] = w.read(path)
		})
	}
	wg.Wait()
	w.importers = make(map[string][]string)
	for i, path := range paths {
		w.add(read[i])
		seen := make(map[string]bool)
		for _, f := range read[i].files {
			for _, imp := range f.imports {
				if imp != path && !seen[imp] {
					seen[imp] = true
					w.importers[imp] = append(w.importers[imp], path)
				}
			}
		}
	}
	return w.packages, w.importers
}

// linknamed returns the files of the owned packages that have a //go:linkname
// directive, reading only those changed since the last time.
func (w *workspace) linknamed() []string {
	dirs := sortedKeys(w.dirs)
	found := make([][]string, len(dirs))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 2*runtime.GOMAXPROCS(0))
	for i, dir := range dirs {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			for _, path := range goFiles(dir, w.open[dir]) {
				if w.src.Cache.hasLinkname(path, slices.Contains(w.open[dir], path), w.src.ReadFile) {
					found[i] = append(found[i], path)
				}
			}
		})
	}
	wg.Wait()
	return slices.Concat(found...)
}

// goFiles returns dir's Go files the go command may build, those in open
// included, in order.
func goFiles(dir string, open []string) []string {
	names := slices.Clone(open)
	if entries, err := os.ReadDir(dir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				names = append(names, filepath.Join(dir, ent.Name()))
			}
		}
	}
	slices.Sort(names)
	return slices.DeleteFunc(slices.Compact(names), func(path string) bool {
		base := filepath.Base(path)
		return !strings.HasSuffix(base, ".go") || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_")
	})
}

// readDir reads dir's Go files, the unsaved ones in open included. A file
// that cannot be read or has no package clause is left out: the go command
// does not build it either.
func readDir(src *Source, seed maphash.Seed, meta *graph.Package, open []string) []*sourceFile {
	var files []*sourceFile
	for _, path := range goFiles(meta.Dir, open) {
		data, err := src.ReadFile(path)
		if err != nil {
			continue
		}
		hash := maphash.Bytes(seed, data)
		h := src.Cache.header(hash, func() header { return readHeader(path, data) })
		if h.clause == "" {
			continue
		}
		f := &sourceFile{path: path, data: data, clause: h.clause, imports: h.imports, locals: h.locals}
		read := func(name string) ([]byte, error) {
			if name == path {
				return data, nil
			}
			return src.ReadFile(name)
		}
		f.excluded = meta.Excluded(path, read, slices.Contains(open, path))
		files = append(files, f)
	}
	return files
}

// readHeader parses the package clause and imports of data.
func readHeader(path string, data []byte) header {
	file, _ := parser.ParseFile(token.NewFileSet(), path, data, parser.ImportsOnly)
	if file == nil || file.Name == nil {
		return header{}
	}
	h := header{clause: file.Name.Name}
	for _, spec := range file.Imports {
		if imp, err := strconv.Unquote(spec.Path.Value); err == nil {
			local := ""
			if spec.Name != nil {
				local = spec.Name.Name
			}
			h.imports = append(h.imports, imp)
			h.locals = append(h.locals, local)
		}
	}
	return h
}

// guessName returns the package name of a directory the go command reported
// none for, one holding only test or excluded files.
func guessName(files []*sourceFile) string {
	for _, f := range files {
		if !f.excluded {
			return strings.TrimSuffix(f.clause, "_test")
		}
	}
	return ""
}

// closure returns roots and every workspace package depending on one of
// them.
func (w *workspace) closure(roots ...string) map[string]bool {
	packages, importers := w.all()
	seen := make(map[string]bool)
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if seen[path] || packages[path] == nil {
			continue
		}
		seen[path] = true
		queue = append(queue, importers[path]...)
	}
	return seen
}

// withTestImports adds to paths the packages an external test of one of them
// imports that depend on it: they are checked again against the test's view
// of it, so they are needed from source.
func (w *workspace) withTestImports(paths map[string]bool) map[string]bool {
	out := maps.Clone(paths)
	for _, path := range sortedKeys(paths) {
		var imports []string
		for _, f := range w.pkg(path).externalTest() {
			imports = append(imports, f.imports...)
		}
		w.addDependents(out, path, imports)
	}
	return out
}

// withIntermediates adds to paths the packages through which one of them
// imports a package of roots: checked from source like it, they see the same
// types of the root.
func (w *workspace) withIntermediates(paths map[string]bool, roots []string) map[string]bool {
	out := maps.Clone(paths)
	for _, root := range roots {
		var imports []string
		for _, path := range sortedKeys(paths) {
			if path == root {
				continue
			}
			for _, f := range w.pkg(path).files {
				imports = append(imports, f.imports...)
			}
		}
		w.addDependents(out, root, imports)
	}
	return out
}

// addDependents adds to paths those of queue that depend on root, and what
// they import that does.
func (w *workspace) addDependents(paths map[string]bool, root string, queue []string) {
	// Only an owned package other than root can depend on it, and finding
	// the dependents reads the whole workspace.
	if !slices.ContainsFunc(queue, func(imp string) bool { return imp != root && w.owns(imp) }) {
		return
	}
	dependents := w.closure(root)
	seen := map[string]bool{root: true}
	for len(queue) > 0 {
		imp := queue[0]
		queue = queue[1:]
		if seen[imp] || !dependents[imp] {
			continue
		}
		seen[imp] = true
		paths[imp] = true
		for _, f := range w.pkg(imp).base() {
			queue = append(queue, f.imports...)
		}
	}
}
