package rename

import (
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

// workspace is the files of every owned package.
type workspace struct {
	src      *Source
	packages map[string]*dirPackage // by import path
	byDir    map[string]*dirPackage
	// importers maps an import path to the workspace packages importing it
	// from any of their files.
	importers map[string][]string
	parses    *parseMemo
	// checked are the programs type-checked so far, by what they check.
	checked map[string]*program
}

// scan reads every owned package's directory.
func scan(src *Source) *workspace {
	w := &workspace{
		src:       src,
		packages:  make(map[string]*dirPackage),
		byDir:     make(map[string]*dirPackage),
		importers: make(map[string][]string),
		parses:    newParseMemo(),
		checked:   make(map[string]*program),
	}
	open := make(map[string][]string)
	for _, path := range src.OpenFiles {
		open[filepath.Dir(path)] = append(open[filepath.Dir(path)], path)
	}
	paths := make([]string, 0, len(src.Snapshot.Packages))
	for path, p := range src.Snapshot.Packages {
		if p.ForTest == "" && p.Dir != "" && src.owned(path) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	if src.Cache == nil {
		src.Cache = &Cache{}
	}
	seed := src.Cache.hashSeed()
	read := make([]*dirPackage, len(paths))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 2*runtime.GOMAXPROCS(0))
	for i, path := range paths {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			meta := src.Snapshot.Packages[path]
			p := &dirPackage{path: path, name: meta.Name, dir: meta.Dir, meta: meta}
			p.files = readDir(src, seed, meta, open[meta.Dir])
			if p.name == "" {
				p.name = guessName(p.files)
			}
			read[i] = p
		})
	}
	wg.Wait()
	for _, p := range read {
		w.packages[p.path] = p
		w.byDir[p.dir] = p
	}
	for _, path := range paths {
		p := w.packages[path]
		seen := make(map[string]bool)
		for _, f := range p.files {
			for _, imp := range f.imports {
				if imp != path && !seen[imp] {
					seen[imp] = true
					w.importers[imp] = append(w.importers[imp], path)
				}
			}
		}
	}
	return w
}

// readDir reads dir's Go files, the unsaved ones in open included. A file
// that cannot be read or has no package clause is left out: the go command
// does not build it either.
func readDir(src *Source, seed maphash.Seed, meta *graph.Package, open []string) []*sourceFile {
	names := slices.Clone(open)
	if entries, err := os.ReadDir(meta.Dir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				names = append(names, filepath.Join(meta.Dir, ent.Name()))
			}
		}
	}
	slices.Sort(names)
	var files []*sourceFile
	for _, path := range slices.Compact(names) {
		base := filepath.Base(path)
		if !strings.HasSuffix(base, ".go") || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
			continue
		}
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
	seen := make(map[string]bool)
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if seen[path] || w.packages[path] == nil {
			continue
		}
		seen[path] = true
		queue = append(queue, w.importers[path]...)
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
		for _, f := range w.packages[path].externalTest() {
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
			for _, f := range w.packages[path].files {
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
	if len(queue) == 0 {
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
		for _, f := range w.packages[imp].base() {
			queue = append(queue, f.imports...)
		}
	}
}
