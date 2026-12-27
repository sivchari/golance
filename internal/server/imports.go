package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/mod/module"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depindex"
	"github.com/sivchari/golance/internal/graph"
)

// importResolver says why an import cannot be used, and has the go command
// look up those the loaded graph lacks: an edit can import any package of the
// standard library or the build list, or one just created, which no load has
// seen. The messages are gopls's.
type importResolver struct {
	s *Server
	// finder keeps what lookups have to know about the go command.
	finder graph.Finder
	// lookup is finder.Lookup.
	lookup func(ctx context.Context, opts graph.Options, paths []string) (map[string]*graph.Package, error)
	// ctx bounds every lookup; close cancels it.
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// pending holds the running lookup of each path.
	pending map[string]*importLookup
	// absent holds the paths a lookup found nothing to load for.
	absent map[string]*absentImport
	// logged holds the failures already logged.
	logged map[string]bool
	// changes counts the calls to stale.
	changes int
}

// importLookup is one run of the go command.
type importLookup struct {
	cancel context.CancelFunc
	paths  []string
	// changes is importResolver.changes at the start of the run.
	changes int
	// waiters holds, for each path still wanted, the directory of every
	// package importing it, by package path.
	waiters map[string]map[string]string
}

// absentImport is a path with no package to load.
type absentImport struct {
	// detail is the second error gopls reports, if any.
	detail string
	// stale is set once files have changed since the lookup.
	stale bool
}

func newImportResolver(s *Server) *importResolver {
	ctx, cancel := context.WithCancel(context.Background())
	r := &importResolver{
		s:       s,
		ctx:     ctx,
		cancel:  cancel,
		pending: make(map[string]*importLookup),
		absent:  make(map[string]*absentImport),
		logged:  make(map[string]bool),
	}
	r.lookup = r.finder.Lookup
	return r
}

// close abandons the running lookups.
func (r *importResolver) close() { r.cancel() }

// check implements check.ImportHooks.Check. It starts the lookups the
// unit's imports need and abandons those no importer wants any more.
func (r *importResolver) check(dir, pkgPath string, paths []string) map[string]check.ImportProblem {
	ws := r.s.workspace()
	if ws == nil || isDependency(ws, pkgPath) {
		return nil
	}
	problems := make(map[string]check.ImportProblem)
	var wanted []string
	cycles := newCycleFinder(ws.snap, pkgPath)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.releaseLocked(pkgPath, paths)
	for _, path := range paths {
		if path == "C" || path == "unsafe" {
			continue
		}
		node, known := ws.snap.Package(path)
		switch {
		case known && len(node.GoFiles) > 0:
			if p, ok := cycles.problem(path); ok {
				problems[path] = p
			} else if p, ok := check.RuleProblem(ws.snap, pkgPath, path, node); ok {
				problems[path] = p
			}
		case !lookupable(path):
			problems[path] = missingImport(path, "")
		case known:
			// The load asked the go command already.
			problems[path] = missingImport(path, excludedDetail(path, node.Errors))
		default:
			a := r.absent[path]
			if a == nil {
				problems[path] = check.ImportProblem{Pending: true}
				wanted = append(wanted, path)
				continue
			}
			problems[path] = missingImport(path, a.detail)
			if a.stale {
				wanted = append(wanted, path)
			}
		}
	}
	r.startLocked(ws, dir, pkgPath, wanted)
	return problems
}

// importHooks returns the server's say in how the imports of its engines'
// checks resolve.
func (s *Server) importHooks() *check.ImportHooks {
	return &check.ImportHooks{Check: s.imports.check, Rules: s.importRules, Failed: s.imports.failed}
}

// importRules implements check.ImportHooks.Rules.
func (s *Server) importRules(pkgPath string, paths []string) map[string]check.ImportProblem {
	ws := s.workspace()
	if ws == nil {
		return nil
	}
	return check.RuleProblems(ws.snap, pkgPath, paths)
}

// isDependency reports whether pkgPath is a package of the standard library
// or a module dependency, whose imports are not edited.
func isDependency(ws *workspace, pkgPath string) bool {
	node, ok := ws.snap.Package(pkgPath)
	if !ok || node.Root || node.ForTest != "" {
		return false
	}
	rel, err := filepath.Rel(ws.root, node.Dir)
	return err != nil || !filepath.IsLocal(rel)
}

// lookupable reports whether path can be handed to the go command as one
// package, not as a pattern standing for many.
func lookupable(path string) bool {
	switch path {
	case "all", "cmd", "std", "tool", "work":
		return false
	}
	return module.CheckImportPath(path) == nil
}

// missingImport is the problem of a path no package can be loaded for.
func missingImport(path, detail string) check.ImportProblem {
	return check.ImportProblem{
		Reason:       fmt.Sprintf("no required module provides package %q", path),
		Detail:       detail,
		DetailSource: check.SourceCompiler,
	}
}

// excludedDetail returns what gopls adds about a package all of whose files
// build constraints exclude, given the go command's errors for it.
func excludedDetail(path string, errs []string) string {
	for _, e := range errs {
		if strings.Contains(e, "build constraints exclude all Go files") {
			return fmt.Sprintf("error while importing %s: %s", path, e)
		}
	}
	return ""
}

// cycleFinder tells which imports of one package close an import cycle. Only
// a package that imports it, directly or through others, can: finding those
// first keeps an import from being searched through everything it depends on.
type cycleFinder struct {
	snap *graph.Snapshot
	from string
	// reaching holds from and the packages that import it. It has those whose
	// tests alone do too, so membership is necessary, not sufficient.
	reaching map[string]bool
}

func newCycleFinder(snap *graph.Snapshot, from string) *cycleFinder {
	reaching := map[string]bool{from: true}
	for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
		for _, importer := range snap.Importers(queue[0]) {
			if !reaching[importer] {
				reaching[importer] = true
				queue = append(queue, importer)
			}
		}
	}
	return &cycleFinder{snap: snap, from: from, reaching: reaching}
}

// problem reports whether the import of to closes an import cycle that is to
// be reported there. Such an import is not resolved, which also keeps the
// check from waiting on itself.
func (f *cycleFinder) problem(to string) (check.ImportProblem, bool) {
	snap, from := f.snap, f.from
	node, ok := snap.Package(from)
	if !ok {
		return check.ImportProblem{}, false
	}
	chain := f.chain(to)
	if chain == nil {
		return check.ImportProblem{}, false
	}
	// The go command names one package of a cycle it loaded: reporting and
	// breaking it there is enough. A cycle an edit closes is reported where
	// the edit is.
	loaded := slices.Contains(node.Imports, to) || slices.Contains(node.TestImports, to)
	if loaded && !closesCycle(node) && slices.ContainsFunc(chain, func(path string) bool {
		p, ok := snap.Package(path)
		return ok && closesCycle(p)
	}) {
		return check.ImportProblem{}, false
	}
	return check.ImportProblem{
		Reason:       fmt.Sprintf("missing metadata for import of %q", to),
		Detail:       "import cycle not allowed",
		DetailSource: check.SourceGoList,
	}, true
}

func closesCycle(p *graph.Package) bool {
	return slices.ContainsFunc(p.Errors, func(e string) bool { return strings.Contains(e, "import cycle not allowed") })
}

// chain returns the packages of an import chain from to to the finder's
// package, both ends included and the latter first, or nil if to does not
// reach it.
func (f *cycleFinder) chain(to string) []string {
	visited := make(map[string]bool)
	var walk func(path string) []string
	walk = func(path string) []string {
		if path == f.from {
			return []string{path}
		}
		if !f.reaching[path] || visited[path] {
			return nil
		}
		visited[path] = true
		p, ok := f.snap.Package(path)
		if !ok {
			return nil
		}
		for _, next := range p.Imports {
			if rest := walk(next); rest != nil {
				return append(rest, path)
			}
		}
		return nil
	}
	return walk(to)
}

// releaseLocked withdraws pkgPath from the lookups of paths it no longer
// imports, and cancels a lookup nothing waits for.
func (r *importResolver) releaseLocked(pkgPath string, imports []string) {
	for path, l := range r.pending {
		if slices.Contains(imports, path) {
			continue
		}
		delete(l.waiters[path], pkgPath)
		if len(l.waiters[path]) > 0 {
			continue
		}
		delete(l.waiters, path)
		delete(r.pending, path)
		if len(l.waiters) == 0 {
			l.cancel()
		}
	}
}

// startLocked looks up those of paths no lookup is running for.
func (r *importResolver) startLocked(ws *workspace, dir, pkgPath string, paths []string) {
	var fresh []string
	for _, path := range paths {
		if l := r.pending[path]; l != nil {
			l.waiters[path][pkgPath] = dir
			continue
		}
		fresh = append(fresh, path)
	}
	if len(fresh) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	l := &importLookup{cancel: cancel, paths: fresh, changes: r.changes, waiters: make(map[string]map[string]string, len(fresh))}
	for _, path := range fresh {
		r.pending[path] = l
		l.waiters[path] = map[string]string{pkgPath: dir}
	}
	opts := r.options(ws)
	configKey := ws.snap.ConfigKey()
	r.s.spawn(func(context.Context) {
		defer cancel()
		r.run(ctx, l, opts, configKey)
	})
}

// options is what a lookup in ws runs under.
func (r *importResolver) options(ws *workspace) graph.Options {
	opts := ws.snap.LoadOptions()
	opts.Dir, opts.Offline = ws.root, r.s.opts.Offline
	return opts
}

// prime has the first lookup in ws spared the wait for go env. It runs go
// env itself, on the goroutine that loaded ws, so that nothing is left running
// behind the load.
func (r *importResolver) prime(ctx context.Context, ws *workspace) {
	if r == nil || ws == nil {
		return
	}
	if err := r.finder.Prime(ctx, r.options(ws)); err != nil && ctx.Err() == nil {
		r.s.logger.Printf("server: %v", err)
	}
}

// run performs l, installs what it found and has the waiting packages
// checked again.
func (r *importResolver) run(ctx context.Context, l *importLookup, opts graph.Options, configKey string) {
	pkgs, err := r.lookup(ctx, opts, l.paths)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		r.s.logger.Printf("server: %v", err)
	}
	found := slices.ContainsFunc(l.paths, func(path string) bool { return pkgs[path] != nil && len(pkgs[path].GoFiles) > 0 })
	// Installed while the paths are still pending, so that no check sees them
	// as neither.
	if found {
		r.s.extendWorkspace(configKey, pkgs)
	}

	r.mu.Lock()
	waiting := make(map[string]string)
	for _, path := range l.paths {
		if r.pending[path] != l {
			continue
		}
		delete(r.pending, path)
		maps.Copy(waiting, l.waiters[path])
		p := pkgs[path]
		if p != nil && len(p.GoFiles) > 0 {
			delete(r.absent, path)
			continue
		}
		var errs []string
		if p != nil {
			errs = p.Errors
		}
		r.absent[path] = &absentImport{detail: excludedDetail(path, errs), stale: l.changes != r.changes}
	}
	r.mu.Unlock()
	r.s.recheckImports(waiting)
}

// stale has every path found absent looked up again when next imported, since
// files that may provide it have changed. It is reported as absent meanwhile.
func (r *importResolver) stale() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes++
	for _, a := range r.absent {
		a.stale = true
	}
}

// failed implements check.ImportHooks.Failed: it logs, once, what the
// diagnostic leaves out.
func (r *importResolver) failed(path string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, errColdGate) {
		return
	}
	msg := fmt.Sprintf("server: import %s: %v", path, err)
	r.mu.Lock()
	seen := r.logged[msg]
	r.logged[msg] = true
	r.mu.Unlock()
	if !seen {
		r.s.logger.Printf("%s", msg)
	}
}

// recheckImports checks again the packages, given as directory by package
// path, whose imports have been looked up, and those depending on them.
func (s *Server) recheckImports(waiting map[string]string) {
	ws := s.workspace()
	if ws == nil || len(waiting) == 0 {
		return
	}
	paths := slices.Collect(maps.Keys(waiting))
	dirs := slices.Collect(maps.Values(waiting))
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	dependents := closureDirs(ws, withImporters(ws.snap, paths))
	dependents = slices.DeleteFunc(dependents, func(dir string) bool { return slices.Contains(dirs, dir) })

	ws.rootFallback.Forget(append(slices.Clone(dirs), dependents...))
	s.analyzers.dependenciesChanged(append(slices.Clone(dirs), dependents...))
	ws.engine.Forget(dirs)
	for _, dir := range dirs {
		ws.engine.Invalidate(dir)
	}
	ws.engine.InvalidateDependency(dependents)
}

// extendWorkspace adds pkgs, looked up under the configuration configKey, to
// the current workspace, keeping everything already loaded and checked.
func (s *Server) extendWorkspace(configKey string, pkgs map[string]*graph.Package) {
	// A reload would otherwise install over this, or this over a reload.
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	s.setWorkspaceMu.Lock()
	defer s.setWorkspaceMu.Unlock()

	old := s.ws.Load()
	if old == nil || old.snap.ConfigKey() != configKey {
		return
	}
	loaded := s.editor.base()
	snap := loaded.With(pkgs)
	if snap == loaded {
		return
	}
	s.putGraphLocked(old, s.editor.apply(snap))
}

// putGraphLocked puts snap in place of old's graph, keeping everything checked.
// s.setWorkspaceMu must be held.
func (s *Server) putGraphLocked(old *workspace, snap *graph.Snapshot) {
	// The providers learn the new packages in place: their key is set so that
	// the next reload, finding the same dependencies, keeps them too.
	s.depProviderMu.Lock()
	s.depProviderSrc.retarget(snap)
	s.depProviderKey = depsKey(snap)
	s.depMethodSetsVal = depindex.NewLazy(snap, os.ReadFile)
	s.depProviderMu.Unlock()
	old.graphSrc.Retarget(snap)

	ws := *old
	ws.snap = snap
	ws.pkgNameIndex = buildPkgNameIndex(snap)
	s.ws.Store(&ws)
	s.refreshIndexResolver(ws.root, snap, s.idx.Load())
}
