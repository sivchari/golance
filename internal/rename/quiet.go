package rename

import (
	"bytes"
	"go/ast"
	"go/types"
	"maps"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// A rename of a concrete method is quiet if no interface the workspace can
// see requires a method of either name. Which types satisfy which interfaces
// then stays what it is, so only the packages spelling a name can change: the
// others neither select the method nor rely on it unnamed.

// quiet reports whether renaming the concrete method declared in roots is
// quiet. An interface requiring a method spells its name where it is written,
// so the workspace is searched by syntax, the dependencies by their decoded
// types, and the predeclared error interface by name. What cannot be searched
// counts as requiring it.
func (a *Analysis) quiet(roots []string) bool {
	const errorMethod = "Error"
	// A query for references has no new name.
	if a.next == "" || a.old == errorMethod || a.next == errorMethod || a.src.Importer == nil {
		return false
	}
	return !a.workspaceRequires() && !a.dependenciesRequire(roots)
}

// workspaceRequires reports whether an interface written in the workspace has
// a method of either name, or a file spelling one cannot be parsed.
func (a *Analysis) workspaceRequires() bool {
	packages, _ := a.ws.all()
	var found atomic.Bool
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, p := range packages {
		for _, f := range p.files {
			if !bytes.Contains(f.data, []byte(a.old)) && !bytes.Contains(f.data, []byte(a.next)) {
				continue
			}
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				// The parse is kept for the type check.
				if parsed := a.ws.parses.parse(f); parsed.err != nil || requires(parsed.file, a.old, a.next) {
					found.Store(true)
				}
			})
		}
	}
	wg.Wait()
	return found.Load()
}

// requires reports whether an interface written in file has a method named one
// of names.
func requires(file *ast.File, names ...string) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if t, ok := n.(*ast.InterfaceType); ok {
			for _, m := range t.Methods.List {
				found = found || slices.ContainsFunc(m.Names, func(id *ast.Ident) bool { return slices.Contains(names, id.Name) })
			}
		}
		return !found
	})
	return found
}

// dependenciesRequire reports whether a dependency with an interface requiring
// a method of either name, or one that cannot be read, is imported where a
// type of roots can be seen.
func (a *Analysis) dependenciesRequire(roots []string) bool {
	search := &interfaceSearch{names: []string{a.old, a.next}, seen: make(map[types.Type]bool)}
	for _, path := range a.ws.dependencies(a.ws.closure(roots...)) {
		pkg, err := a.src.Importer.ImportFrom(path, "", 0)
		if err != nil || !pkg.Complete() {
			return true
		}
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			search.walk(scope.Lookup(name).Type())
		}
		if search.found {
			return true
		}
	}
	return false
}

// dependencies returns the packages outside the workspace that those of paths
// import, directly or through packages of the workspace, in order. A
// dependency's type can arrive through a package that knows nothing of paths.
func (w *workspace) dependencies(paths map[string]bool) []string {
	out := make(map[string]bool)
	seen := make(map[string]bool)
	queue := sortedKeys(paths)
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if seen[path] {
			continue
		}
		seen[path] = true
		for _, f := range w.pkg(path).files {
			for _, imp := range f.imports {
				switch {
				case imp == "unsafe" || imp == "C":
				case w.owns(imp):
					queue = append(queue, imp)
				default:
					out[imp] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(out))
}

// interfaceSearch looks through types for an interface requiring a method of
// one of names.
type interfaceSearch struct {
	names []string
	seen  map[types.Type]bool
	found bool
}

func (s *interfaceSearch) walk(t types.Type) {
	if t == nil || s.found || s.seen[t] {
		return
	}
	s.seen[t] = true
	switch t := t.(type) {
	case *types.Alias:
		// A generic alias has constraints its right-hand side does not show.
		s.walkConstraints(t.TypeParams())
		s.walk(types.Unalias(t))
	case *types.Named:
		s.walk(t.Underlying())
		for m := range t.Methods() {
			s.walk(m.Type())
		}
		s.walkConstraints(t.TypeParams())
		for arg := range t.TypeArgs().Types() {
			s.walk(arg)
		}
	case *types.Interface:
		s.walkInterface(t)
	case *types.Signature:
		s.walkConstraints(t.TypeParams())
		s.walk(t.Params())
		s.walk(t.Results())
	case *types.Tuple:
		for v := range t.Variables() {
			s.walk(v.Type())
		}
	default:
		s.walkComposite(t)
	}
}

func (s *interfaceSearch) walkConstraints(params *types.TypeParamList) {
	for p := range params.TypeParams() {
		s.walk(p.Constraint())
	}
}

func (s *interfaceSearch) walkInterface(t *types.Interface) {
	for m := range t.Methods() {
		s.found = s.found || slices.Contains(s.names, m.Name())
		s.walk(m.Type())
	}
	for e := range t.EmbeddedTypes() {
		s.walk(e)
	}
}

func (s *interfaceSearch) walkComposite(t types.Type) {
	switch t := t.(type) {
	case *types.Pointer:
		s.walk(t.Elem())
	case *types.Slice:
		s.walk(t.Elem())
	case *types.Array:
		s.walk(t.Elem())
	case *types.Chan:
		s.walk(t.Elem())
	case *types.Map:
		s.walk(t.Key())
		s.walk(t.Elem())
	case *types.Struct:
		for f := range t.Fields() {
			s.walk(f.Type())
		}
	case *types.Union:
		for term := range t.Terms() {
			s.walk(term.Type())
		}
	}
}

// spellingNext reports whether a file of one of paths has the new name as a
// word.
func (a *Analysis) spellingNext(paths map[string]bool) bool {
	name := []byte(a.next)
	word := regexp.MustCompile(`\b` + regexp.QuoteMeta(a.next) + `\b`)
	for path := range paths {
		// Looking for the bytes first is far cheaper than the pattern.
		if slices.ContainsFunc(a.ws.pkg(path).files, func(f *sourceFile) bool { return bytes.Contains(f.data, name) && word.Match(f.data) }) {
			return true
		}
	}
	return false
}

// spelling returns the packages of paths with a file spelling either name.
func (a *Analysis) spelling(paths map[string]bool) map[string]bool {
	out := maps.Clone(paths)
	maps.DeleteFunc(out, func(path string, _ bool) bool {
		return !(selection{names: []string{a.old, a.next}}).mentions(a.ws.pkg(path).files)
	})
	return out
}

// readQuietly selects the packages a quiet rename type-checks: those of roots
// and of the seeds, and the dependents spelling either name.
func (a *Analysis) readQuietly() {
	dependents := a.ws.closure(a.roots...)
	// A new name no dependent spells clashes with nothing, unless a type from
	// outside has it, which the check of the targets tells.
	a.fresh = !a.spellingNext(dependents)
	paths := a.spelling(dependents)
	maps.Copy(paths, a.seedPackages)
	for _, root := range a.roots {
		paths[root] = true
	}
	a.paths = a.ws.withIntermediates(paths, a.roots)
	a.sel = selection{names: []string{a.old, a.next}, whole: map[string]bool{}}
}

// unclashed reports whether no type the renamed method is declared on or
// selected through has a member of the new name, ambiguous ones included:
// only a type from outside the workspace could bring one the sources do not
// spell.
func (a *Analysis) unclashed(found *renamed) bool {
	has := func(recv types.Type, pkg *types.Package) bool {
		obj, index, _ := types.LookupFieldOrMethod(recv, true, pkg, a.next)
		return obj != nil || index != nil
	}
	for i := range found.uses {
		if fn, ok := found.uses[i].declares.(*types.Func); ok && fn.Signature().Recv() != nil && has(fn.Signature().Recv().Type(), fn.Pkg()) {
			return false
		}
	}
	for _, u := range a.prog.units {
		if u.info == nil {
			continue
		}
		for sel, selection := range u.info.Selections {
			if sel.Sel.Name != a.old {
				continue
			}
			pos := a.prog.fset.PositionFor(sel.Sel.Pos(), false)
			if found.edits[pos.Filename][pos.Offset] && has(selection.Recv(), u.types) {
				return false
			}
		}
	}
	return true
}
