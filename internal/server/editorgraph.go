package server

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
)

// editorListDelay is how long the editor is quiet before the go command is
// asked about its new packages, so that typing a package clause or an import
// path does not ask once per keystroke.
const editorListDelay = 200 * time.Millisecond

// editorGraph is what the editor holds and the loaded import graph does not:
// the packages of directories it has none for, saved or not, and the imports
// of open files. The workspace's graph is the loaded one edited by it.
type editorGraph struct {
	overlay *overlay.Overlay
	// list is graph.Finder.LookupDirs.
	list func(context.Context, graph.Options, []string, map[string][]byte) (map[string]*graph.Package, error)
	// listing admits one list at a time.
	listing sync.Mutex

	mu sync.Mutex
	// loaded is the graph the workspace's was last made from.
	loaded *graph.Snapshot
	// headers holds, by path, what each Go file seen said last.
	headers map[string]fileHeader
	// dirs holds the directories loaded has no package for.
	dirs map[string]*editorDir
	// imports is what the graph installed last has of unsaved imports.
	imports map[string][]string
	queued  map[string]bool
	timer   *time.Timer
}

func newEditorGraph(ov *overlay.Overlay, list func(context.Context, graph.Options, []string, map[string][]byte) (map[string]*graph.Package, error)) *editorGraph {
	return &editorGraph{
		overlay: ov, list: list,
		headers: make(map[string]fileHeader), dirs: make(map[string]*editorDir), queued: make(map[string]bool),
	}
}

// editorDir is one directory the loaded graph has no package for.
type editorDir struct {
	// shape is the headers of its files when the go command was last asked,
	// or is about to be.
	shape string
	// pkgs is what it answered.
	pkgs map[string]*graph.Package
}

// fileHeader is what a file says of its package: its clause and imports, both
// zero if it has no clause.
type fileHeader struct {
	name    string
	imports []string
}

func (h fileHeader) equal(other fileHeader) bool {
	return h.name == other.name && slices.Equal(h.imports, other.imports)
}

func (e *editorGraph) header(path string) fileHeader {
	src, err := e.overlay.ReadFile(path)
	if err != nil {
		return fileHeader{}
	}
	// What parses before an error is what the file says so far.
	f, _ := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
	if f == nil || f.Name == nil || f.Name.Name == "_" {
		return fileHeader{}
	}
	h := fileHeader{name: f.Name.Name}
	for _, spec := range f.Imports {
		if imp, err := strconv.Unquote(spec.Path.Value); err == nil && imp != "" {
			h.imports = append(h.imports, imp)
		}
	}
	slices.Sort(h.imports)
	h.imports = slices.Compact(h.imports)
	return h
}

// listable reports whether dir is one the workspace pattern "./..." of root
// would match.
func listable(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	return rel == "." || !slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), func(elem string) bool {
		return elem == "testdata" || elem == "vendor" || strings.HasPrefix(elem, ".") || strings.HasPrefix(elem, "_")
	})
}

// unlisted reports whether the package of dir is the editor graph's to find.
func (e *editorGraph) unlisted(dir string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.loaded != nil && e.loaded.PackageOfDir(dir) == "" && listable(e.loaded.Dir(), dir)
}

// update reads what the Go files at paths say now. It returns the directories
// left without a Go file, whether the go command has to be asked about
// others, and whether the graph has to be made again.
func (e *editorGraph) update(paths []string) (emptied []string, ask, changed bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.loaded == nil {
		return nil, false, false
	}
	var imports bool
	// Once per directory, however many of its files appeared at once.
	unlisted := make(map[string]bool)
	for _, path := range paths {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		h := e.header(path)
		if old, seen := e.headers[path]; seen && h.equal(old) {
			continue
		}
		e.headers[path] = h
		switch dir := filepath.Dir(path); {
		case e.loaded.PackageOfDir(dir) != "":
			imports = true
		case listable(e.loaded.Dir(), dir):
			unlisted[dir] = true
		}
	}
	for dir := range unlisted {
		shape := e.shapeLocked(dir)
		d := e.dirs[dir]
		switch {
		case shape == "":
			if d != nil {
				delete(e.dirs, dir)
				delete(e.queued, dir)
				emptied = append(emptied, dir)
			}
		case d == nil:
			e.dirs[dir] = &editorDir{shape: shape}
			e.queued[dir], ask = true, true
		case d.shape != shape:
			d.shape = shape
			e.queued[dir], ask = true, true
		}
	}
	changed = len(emptied) > 0 || imports && !maps.EqualFunc(e.imports, e.unsavedImportsLocked(e.loaded, e.addedLocked(e.loaded)), slices.Equal)
	return emptied, ask, changed
}

// shapeLocked identifies what the go command would be told of dir: the headers
// of its Go files, as the editor has them. It is empty if none has a package
// clause.
func (e *editorGraph) shapeLocked(dir string) string {
	files := e.overlay.OpenFilesInDir(dir)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		files = append(files, filepath.Join(dir, entry.Name()))
	}
	slices.Sort(files)
	var shape strings.Builder
	for _, path := range slices.Compact(files) {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		if h := e.header(path); h.name != "" {
			fmt.Fprintf(&shape, "%q %s %q\n", path, h.name, h.imports)
		}
	}
	return shape.String()
}

// unsavedImportsLocked returns, by importing package, the imports of open files
// that loaded does not have, of the packages of loaded or added.
func (e *editorGraph) unsavedImportsLocked(loaded *graph.Snapshot, added map[string]*graph.Package) map[string][]string {
	out := make(map[string][]string)
	for _, path := range e.overlay.OpenFiles() {
		h := e.headers[path]
		pkgPath := loaded.PackageOfFile(path)
		// The package of an external test file the load did not see is not
		// that of its directory.
		if pkgPath == "" && (!strings.HasSuffix(path, "_test.go") || !strings.HasSuffix(h.name, "_test")) {
			pkgPath = loaded.PackageOfDir(filepath.Dir(path))
		}
		if pkgPath == "" {
			continue
		}
		for _, imp := range h.imports {
			_, known := loaded.Package(imp)
			if !known {
				_, known = added[imp]
			}
			if _, found := slices.BinarySearch(loaded.Importers(imp), pkgPath); known && !found {
				out[pkgPath] = append(out[pkgPath], imp)
			}
		}
	}
	for pkgPath, imps := range out {
		slices.Sort(imps)
		out[pkgPath] = slices.Compact(imps)
	}
	return out
}

// addedLocked returns the packages the go command answered with that loaded
// has none for.
func (e *editorGraph) addedLocked(loaded *graph.Snapshot) map[string]*graph.Package {
	added := make(map[string]*graph.Package)
	for dir, d := range e.dirs {
		if loaded.PackageOfDir(dir) == "" {
			maps.Copy(added, d.pkgs)
		}
	}
	return added
}

// forgetLocked drops what loaded, a graph not applied before, makes out of
// date: the listings of the directories it has, and what was seen of the files
// that are to be read again should it lose their package.
func (e *editorGraph) forgetLocked(loaded *graph.Snapshot) {
	maps.DeleteFunc(e.dirs, func(dir string, _ *editorDir) bool { return loaded.PackageOfDir(dir) != "" })
	open := e.overlay.OpenFiles()
	maps.DeleteFunc(e.headers, func(path string, _ fileHeader) bool {
		dir := filepath.Dir(path)
		return e.dirs[dir] == nil && (!slices.Contains(open, path) || loaded.PackageOfDir(dir) == "")
	})
}

// apply returns loaded as the editor has it.
func (e *editorGraph) apply(loaded *graph.Snapshot) *graph.Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	if loaded != e.loaded {
		e.forgetLocked(loaded)
		e.loaded = loaded
	}
	added := e.addedLocked(loaded)
	e.imports = e.unsavedImportsLocked(loaded, added)
	return loaded.Edited(added, e.imports)
}

// base returns the graph the workspace's was last made from.
func (e *editorGraph) base() *graph.Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.loaded
}

// schedule has ask run once the editor has been quiet for editorListDelay.
// Every call passes the same ask.
func (e *editorGraph) schedule(ask func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.timer == nil {
		e.timer = time.AfterFunc(editorListDelay, ask)
		return
	}
	e.timer.Reset(editorListDelay)
}

// take returns the directories to ask the go command about.
func (e *editorGraph) take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	dirs := slices.Sorted(maps.Keys(e.queued))
	clear(e.queued)
	return dirs
}

// answered records pkgs as what the go command says of dirs, and returns the
// rest of pkgs, which they import.
func (e *editorGraph) answered(dirs []string, pkgs map[string]*graph.Package) map[string]*graph.Package {
	e.mu.Lock()
	defer e.mu.Unlock()
	rest := maps.Clone(pkgs)
	for _, dir := range dirs {
		d := e.dirs[dir]
		of := make(map[string]*graph.Package)
		for path, pkg := range pkgs {
			if pkg.Dir == dir && pkg.Name != "" {
				of[path] = pkg
				delete(rest, path)
			}
		}
		if d != nil {
			d.pkgs = of
		}
	}
	return rest
}

// editorChanged brings the import graph in line with what the Go files at
// paths now say, asking the go command about the packages it has none for.
func (s *Server) editorChanged(paths ...string) {
	if s.workspace() == nil {
		return
	}
	emptied, ask, changed := s.editor.update(paths)
	if ask {
		s.editor.schedule(func() { s.spawn(s.listEditorDirs) })
	}
	if changed {
		s.installEditorGraph(emptied, nil)
	}
}

// listEditorDirs asks the go command about the directories queued and installs
// the packages it finds.
func (s *Server) listEditorDirs(ctx context.Context) {
	s.editor.listing.Lock()
	defer s.editor.listing.Unlock()
	ws := s.workspace()
	dirs := s.editor.take()
	if ws == nil || len(dirs) == 0 {
		return
	}
	unsaved := make(map[string][]byte)
	for _, path := range s.overlay.OpenFiles() {
		if src, err := s.overlay.ReadFile(path); err == nil && strings.HasSuffix(path, ".go") {
			unsaved[path] = src
		}
	}
	pkgs, err := s.editor.list(ctx, s.imports.options(ws), dirs, unsaved)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("server: list %s: %v", strings.Join(dirs, " "), err)
		}
		return
	}
	deps := s.editor.answered(dirs, pkgs)
	// A reload would otherwise install over this, or this over a reload.
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	if cur := s.workspace(); cur.snap.ConfigKey() != ws.snap.ConfigKey() {
		deps = nil
	}
	s.installEditorGraph(dirs, deps)
}

// installEditorGraph installs the loaded graph, extended by deps, as the
// editor has it now, and has the packages of dirs, which it may have gained or
// lost, and their importers checked and indexed again.
func (s *Server) installEditorGraph(dirs []string, deps map[string]*graph.Package) {
	s.setWorkspaceMu.Lock()
	old := s.ws.Load()
	loaded := s.editor.base()
	if old == nil || loaded == nil {
		s.setWorkspaceMu.Unlock()
		return
	}
	next := s.editor.apply(loaded.With(deps))
	// The index holds what is saved.
	saved := next.Saved()
	var unread []string
	for _, dir := range dirs {
		if _, ok := saved.Package(next.PackageOfDir(dir)); ok {
			unread = append(unread, next.PackageOfDir(dir))
		}
	}
	// Before the graph lists them, so that no query sees them and does not
	// wait for them to be read.
	s.status.mark(unread...)
	s.putGraphLocked(old, next)
	ws := s.ws.Load()
	s.setWorkspaceMu.Unlock()

	waiting := make(map[string]string)
	for _, dir := range dirs {
		// The engine keeps what a directory was last resolved as until one of
		// its files is focused again.
		for _, path := range s.overlay.OpenFilesInDir(dir) {
			s.focusAndCheck(ws, path)
		}
		for _, snap := range []*graph.Snapshot{old.snap, next} {
			pkgPath := snap.PackageOfDir(dir)
			if pkgPath == "" {
				continue
			}
			waiting[pkgPath] = dir
			for _, importer := range snap.Importers(pkgPath) {
				if pkg, ok := snap.Package(importer); ok {
					waiting[importer] = pkg.Dir
				}
			}
		}
	}
	if len(waiting) == 0 {
		return
	}
	s.recheckImports(waiting)
	s.invalidateClosedRecheck()
	s.scheduleClosedRecheck()

	idx := s.idx.Load()
	if idx == nil {
		// Read once there is one, see openIndexAfterBuild.
		return
	}
	for _, pkgPath := range unread {
		s.spawn(func(ctx context.Context) { _ = s.reindexIfStillCurrent(ctx, s.workspace(), idx, pkgPath) })
	}
}
