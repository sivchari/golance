package rename

import (
	"cmp"
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"go/types"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

type unitKind uint8

const (
	unitBase     unitKind = iota // a package's non-test files
	unitTest                     // the same with its in-package test files
	unitExternal                 // its _test package
	unitExcluded                 // an excluded file and what is built with it
)

// unit is one set of files type-checked together.
type unit struct {
	pkg   *dirPackage
	kind  unitKind
	path  string // of the types.Package
	files []*sourceFile
	// bodies reports whether function bodies are checked and the unit's
	// identifiers examined; otherwise the unit only serves its importers.
	bodies bool
	// config is the configuration an excluded unit is built under, and target
	// the same if the snapshot's cannot answer for its imports.
	config, target *build.Context
	// variant marks a unit of a package without an excluded file of its own,
	// see addVariants.
	variant bool
	// program marks the unit of an excluded file built as a program of its
	// own, whose declarations are not the package's.
	program bool

	done     chan struct{}
	asts     []*ast.File
	types    *types.Package
	info     *types.Info
	errs     []types.Error
	parseErr error
	loadErr  error // why the imports could not be resolved as target builds them
}

// namespace names what u's declarations are declared in: its package, or the
// program its file is.
func (u *unit) namespace() string {
	if u.program {
		return u.files[0].path
	}
	return u.pkg.path
}

// excludedUnits returns a unit for every excluded file of p not already part
// of an earlier one.
func excludedUnits(src *Source, p *dirPackage) []*unit {
	var units []*unit
	covered := make(map[string]bool)
	for _, f := range p.files {
		if !f.excluded || covered[f.path] {
			continue
		}
		u := &unit{pkg: p, kind: unitExcluded, path: p.path, files: []*sourceFile{f}}
		if f.isTest() && f.clause == p.name+"_test" {
			u.path = p.path + "_test"
		}
		if config, cross, ok := src.configFor(p, f.path); ok {
			siblings, alone := src.siblings(p, f, config)
			u.files = append(u.files, siblings...)
			if u.program = alone; !u.program {
				u.config = config
			}
			// Under other tags alone the snapshot's dependencies still hold,
			// but for those it has none of.
			if cross || slices.ContainsFunc(u.files, src.importsUnloaded) {
				u.target = config
			}
		}
		for _, file := range u.files {
			covered[file.path] = true
		}
		units = append(units, u)
	}
	return units
}

// siblings returns the files of p built together with its excluded file f
// under config, and whether f is instead a program of its own, built without
// the files that would be its package.
func (s *Source) siblings(p *dirPackage, f *sourceFile, config *build.Context) (out []*sourceFile, program bool) {
	built := graph.BuiltWith(config, f.path, s.ReadFile)
	for _, other := range p.files {
		switch {
		case other == f || other.clause != f.clause || !graph.Matches(config, other.path, s.ReadFile):
		case built(other.path):
			out = append(out, other)
		default:
			program = true
		}
	}
	return out, program
}

// configFor returns a configuration building the file at path of p, and
// whether it is of another platform or cgo setting than the workspace's, which
// builds dependencies from other files. It reports false if none is known to
// build it.
func (s *Source) configFor(p *dirPackage, path string) (config *build.Context, cross, ok bool) {
	config, ok = p.meta.SatisfyingContext(path, s.ReadFile)
	if !ok {
		return nil, false, false
	}
	host := s.Snapshot.BuildContext()
	cross = config.GOOS != host.GOOS || config.GOARCH != host.GOARCH || config.CgoEnabled != host.CgoEnabled
	return config, cross, true
}

// importsUnloaded reports whether f imports a package the snapshot holds none
// of.
func (s *Source) importsUnloaded(f *sourceFile) bool {
	return slices.ContainsFunc(f.imports, func(path string) bool {
		_, ok := s.Snapshot.Package(path)
		return !ok && !pseudoImport(path)
	})
}

// pseudoImport reports whether importing path loads no package.
func pseudoImport(path string) bool {
	return path == "C" || path == types.Unsafe.Path()
}

// selection says which units a rename examines.
type selection struct {
	// all examines every unit of the closure: a method or field can be
	// reached without being named.
	all bool
	// names are the old and new name; a unit mentioning neither is otherwise
	// only checked as far as its importers need it.
	names []string
	// only says no other package can name the objects.
	only bool
	// files restricts the units examined to those holding one of them, for
	// objects only their own file can name.
	files []string
	// receiverOf, set if the object is a declared receiver, is the type whose
	// methods' receivers are renamed with it, in whichever files declare them.
	receiverOf string
	// whole, if set, are the only packages whose every function body is
	// checked: elsewhere the bodies mentioning neither name are left out. It
	// is set only for an object such a body can neither refer to nor rely on:
	// one that is no member, or a member confined to its package.
	whole map[string]bool
}

// examines reports whether the unit of files is one the rename looks into.
func (s *selection) examines(files []*sourceFile) bool {
	if len(s.files) > 0 {
		return slices.ContainsFunc(files, func(f *sourceFile) bool { return slices.Contains(s.files, f.path) })
	}
	return s.all || s.only || spelledIn(files, s.names)
}

// spelledIn reports whether one of files spells one of names.
func spelledIn(files []*sourceFile, names []string) bool {
	return slices.ContainsFunc(files, func(f *sourceFile) bool { return mentionsAny(f.data, names) })
}

// program is the units of a set of packages, type-checked against each other.
type program struct {
	src   *Source
	ws    *workspace
	sel   selection
	fset  *token.FileSet
	paths map[string]bool // the packages checked from source
	units []*unit
	base  map[string]*unit
	test  map[string]*unit

	// impMu serializes the source's importer, and ownMu guards own.
	impMu sync.Mutex
	ownMu sync.Mutex
	// own has every types.Package checked from source into fset.
	own map[*types.Package]bool
}

// load type-checks the packages in paths, or returns the program last checked
// of ws if that is of the same units.
func load(ctx context.Context, src *Source, ws *workspace, paths map[string]bool, sel *selection) (*program, error) {
	paths = ws.withTestImports(paths)
	p := &program{
		src: src, ws: ws, sel: *sel, fset: ws.parses.fset, paths: paths,
		base: make(map[string]*unit), test: make(map[string]*unit),
		own: make(map[*types.Package]bool),
	}
	for _, path := range sortedKeys(paths) {
		p.addUnits(ws.pkg(path), sel)
	}
	if src.Platform != nil {
		p.addVariants(sel)
	}
	deps := p.requireDeps()
	key := p.key()
	if ws.last != nil && ws.lastKey == key {
		return ws.last, nil
	}
	// The one before is let go before this one is checked.
	ws.last = nil
	if err := p.check(ctx, deps); err != nil {
		return nil, err
	}
	ws.last, ws.lastKey = p, key
	return p, nil
}

// key identifies what p checks of its workspace.
func (p *program) key() string {
	var key strings.Builder
	for _, u := range p.units {
		_, _ = fmt.Fprintf(&key, "%s\x00%t\x00%t\x00", u.id(), u.bodies, p.pruned(u))
	}
	return key.String()
}

// pruned reports whether the function bodies of u that mention neither name
// are left out.
func (p *program) pruned(u *unit) bool { return p.sel.whole != nil && !p.sel.whole[u.pkg.path] }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (p *program) addUnits(dp *dirPackage, sel *selection) {
	base, inTest, external := dp.base(), dp.inTest(), dp.externalTest()
	full := sel.examines
	add := func(kind unitKind, path string, files []*sourceFile, bodies bool) *unit {
		u := &unit{pkg: dp, kind: kind, path: path, files: files, bodies: bodies}
		p.units = append(p.units, u)
		return u
	}
	if len(inTest) > 0 {
		all := append(slices.Clone(base), inTest...)
		p.test[dp.path] = add(unitTest, dp.path, all, full(all))
	}
	if len(base) > 0 {
		// The test unit examines the same files, and resolves them as this
		// one does unless a test file adds a method.
		// A method a test file adds changes nothing for a name local to one
		// file.
		bodies := full(base) && (p.test[dp.path] == nil || len(sel.files) == 0 && p.ws.declaresMethods(inTest))
		p.base[dp.path] = add(unitBase, dp.path, base, bodies)
	}
	if len(external) > 0 {
		add(unitExternal, dp.path+"_test", external, full(external))
	}
	for _, u := range excludedUnits(p.src, dp) {
		if sel.examines(u.files) && (sel.all || spelledIn(u.files, sel.names)) {
			u.bodies = true
			p.units = append(p.units, u)
		}
	}
}

func (w *workspace) declaresMethods(files []*sourceFile) bool {
	for _, f := range files {
		parsed := w.parses.parse(f)
		if parsed.file == nil {
			continue
		}
		for _, decl := range parsed.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil {
				return true
			}
		}
	}
	return false
}

// deps returns the units u's imports resolve to among those checked from
// source.
func (p *program) deps(u *unit) []*unit {
	var out []*unit
	if u.path != u.pkg.path && p.test[u.pkg.path] != nil {
		// A test package sees the variant under test through any import.
		out = append(out, p.test[u.pkg.path])
	}
	for _, f := range u.files {
		for _, imp := range f.imports {
			dep := p.base[imp]
			if imp == u.pkg.path {
				if u.path == imp {
					continue
				}
				if t := p.test[imp]; t != nil {
					dep = t
				}
			}
			if dep != nil {
				out = append(out, dep)
			}
		}
	}
	return out
}

// requireDeps keeps the units reachable from an examined body and returns
// their workspace imports, including the fallback for other build targets.
func (p *program) requireDeps() map[*unit][]*unit {
	deps := make(map[*unit][]*unit)
	var visit func(u *unit)
	visit = func(u *unit) {
		if _, ok := deps[u]; ok {
			return
		}
		deps[u] = p.deps(u)
		for _, d := range deps[u] {
			visit(d)
		}
	}
	for _, u := range p.units {
		if u.bodies {
			visit(u)
		}
	}
	unused := func(u *unit) bool {
		_, ok := deps[u]
		return !ok
	}
	p.units = slices.DeleteFunc(p.units, unused)
	for path, u := range p.base {
		if unused(u) {
			delete(p.base, path)
		}
	}
	for path, u := range p.test {
		if unused(u) {
			delete(p.test, path)
		}
	}
	return deps
}

// check type-checks every unit, dependencies first and in parallel.
func (p *program) check(ctx context.Context, deps map[*unit][]*unit) error {
	order := make([]*unit, 0, len(p.units))
	seen := make(map[*unit]bool)
	var visit func(u *unit)
	visit = func(u *unit) {
		if seen[u] {
			return
		}
		seen[u] = true
		for _, d := range deps[u] {
			visit(d)
		}
		// Only ancestors still being visited lack a channel. Waiting for
		// one would deadlock on an import cycle.
		deps[u] = slices.DeleteFunc(deps[u], func(d *unit) bool { return d.done == nil })
		u.done = make(chan struct{})
		order = append(order, u)
	}
	for _, u := range p.units {
		visit(u)
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, u := range order {
		imports := deps[u]
		wg.Go(func() {
			defer close(u.done)
			for _, d := range imports {
				<-d.done
			}
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() == nil {
				p.checkUnit(ctx, u, imports)
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}

func (p *program) checkUnit(ctx context.Context, u *unit, imports []*unit) {
	for _, f := range u.files {
		parsed := p.ws.parses.parse(f)
		if parsed.err != nil && u.parseErr == nil {
			u.parseErr = parsed.err
		}
		file := parsed.file
		if file == nil {
			continue
		}
		if p.pruned(u) {
			file = prune(p.fset, file, f.data, p.sel.names)
		}
		u.asts = append(u.asts, file)
	}
	imp := &unitImporter{p: p, resolved: make(map[string]*types.Package)}
	for _, d := range imports {
		if d.types != nil {
			imp.resolved[d.path] = d.types
		}
	}
	// With no other package checked from source there is nothing to check
	// again.
	if u.path != u.pkg.path && p.test[u.pkg.path] != nil && len(p.paths) > 1 {
		imp.under = u.pkg.path
		imp.resolved[imp.under] = p.test[imp.under].types
		imp.rebase = p.ws.closure(imp.under)
		delete(imp.rebase, imp.under)
		imp.copies = make(map[string]*types.Package)
	}
	if u.target != nil && p.src.Platform != nil {
		u.loadErr = imp.retarget(ctx, u)
	}
	version, arch := p.goVersion(u.pkg.dir), p.arch(u.target)
	if u.bodies {
		u.types, u.info, u.errs = typecheck.CheckPackage(p.fset, u.asts, u.path, imp, version, arch)
	} else {
		u.types, u.errs = typecheck.CheckDeclarations(p.fset, u.asts, u.path, imp, version, arch)
	}
	p.record(u.types)
	u.loadErr = cmp.Or(u.loadErr, imp.failed)
}

// arch returns the option sizing a package for the architecture of target, or
// for the one the workspace is built for if target is nil.
func (p *program) arch(target *build.Context) typecheck.Option {
	if target == nil {
		return typecheck.WithArch(p.src.Snapshot.BuildContext().GOARCH)
	}
	return typecheck.WithArch(target.GOARCH)
}

// goVersion returns the option checking the package in dir with the Go
// version its module declares.
func (p *program) goVersion(dir string) typecheck.Option {
	var version string
	if p.src.GoVersion != nil {
		version = typecheck.LangVersion(p.src.GoVersion(dir))
	}
	return typecheck.WithGoVersion(version)
}

func (p *program) record(pkg *types.Package) {
	p.ownMu.Lock()
	defer p.ownMu.Unlock()
	p.own[pkg] = true
}

// unitImporter resolves one unit's imports: a workspace package to the one
// checked from source, any other through the source's importer. For a test
// package, every package depending on the package under test is checked
// again against its test variant, as go test builds it.
type unitImporter struct {
	p        *program
	resolved map[string]*types.Package
	under    string                    // the package under test, if rebasing
	rebase   map[string]bool           // the packages to check again
	copies   map[string]*types.Package // those checked again; nil while checking

	// The rest is set by retarget. Nothing checked against the snapshot's
	// dependencies may be mixed with what platform resolves.
	platform types.ImporterFrom
	unit     *unit // whose configuration is built for
	failed   error // why a package checked again does not type-check
}

// Import implements types.Importer.
func (i *unitImporter) Import(path string) (*types.Package, error) { return i.ImportFrom(path, "", 0) }

// ImportFrom implements types.ImporterFrom.
func (i *unitImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	if i.rebase[path] && i.p.paths[path] {
		return i.rebased(path)
	}
	if pkg := i.resolved[path]; pkg != nil {
		return pkg, nil
	}
	if i.under != "" {
		// Reached through a rebased package: the test variant under test
		// depends on it, so it was checked before this unit.
		if u := i.p.base[path]; u != nil && u.types != nil {
			return u.types, nil
		}
	}
	if i.platform != nil {
		return i.platform.ImportFrom(path, "", 0)
	}
	i.p.impMu.Lock()
	defer i.p.impMu.Unlock()
	return i.p.src.Importer.ImportFrom(path, "", 0)
}

// rebased returns path's package checked against what i resolves: the variant
// under test, or another configuration.
func (i *unitImporter) rebased(path string) (*types.Package, error) {
	if pkg, ok := i.copies[path]; ok {
		if pkg == nil {
			return nil, fmt.Errorf("rename: import cycle through %s", path)
		}
		return pkg, nil
	}
	var asts []*ast.File
	var dir string
	var target *build.Context
	if i.unit == nil {
		u := i.p.base[path]
		if u == nil || u.types == nil {
			return nil, fmt.Errorf("rename: package %s is not checked", path)
		}
		asts, dir = u.asts, u.pkg.dir
	} else {
		dir, target = i.p.ws.pkg(path).dir, i.unit.target
		for _, f := range i.p.targetFiles(path, i.unit) {
			parsed := i.p.ws.parses.parse(f)
			if i.failed == nil {
				i.failed = parsed.err
			}
			if parsed.file != nil {
				asts = append(asts, parsed.file)
			}
		}
	}
	i.copies[path] = nil
	pkg, errs := typecheck.CheckDeclarations(i.p.fset, asts, path, i, i.p.goVersion(dir), i.p.arch(target))
	// The snapshot's configuration has its errors reported by the package's
	// own unit; another one has no unit to.
	if i.unit != nil && i.failed == nil {
		i.failed = hardError(errs)
	}
	i.p.record(pkg)
	i.copies[path] = pkg
	return pkg, nil
}
