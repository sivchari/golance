package rename

import (
	"bytes"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// A rename of a concrete method or a struct field is quiet if nothing in the
// workspace or its dependencies relies on the member without naming it. Only
// the packages spelling a name can then change: the others neither select the
// member nor depend on it unnamed.
//
// An interface requiring a method of either name is one such reliance, of a
// method and of a field alike, since a field hides the promoted methods of its
// name. For a field, a second struct type with the field names of the renamed
// one, before or after, is another: converting between the two needs them
// alike, and the converting package need not spell any.

// quiet reports whether renaming the concrete method, or with field set the
// struct field, declared in roots is quiet. An interface or a struct type
// spells its names where it is written, so the workspace is searched by
// syntax, the dependencies by their decoded types, and the predeclared error
// interface by name. What cannot be searched counts as relying on the member.
func (a *Analysis) quiet(roots []string, field bool) bool {
	const errorMethod = "Error"
	// A query for references has no new name.
	if a.next == "" || a.old == errorMethod || a.next == errorMethod || a.src.Importer == nil {
		return false
	}
	// An unkeyed literal of another package cannot set an unexported field.
	if field && token.IsExported(a.old) && !token.IsExported(a.next) {
		return false
	}
	search := &typeSearch{names: []string{a.old, a.next}, structs: make(map[string]bool), seen: make(map[types.Type]bool)}
	return a.workspaceQuiet(roots, field, search) && !a.dependenciesRely(roots, search)
}

// workspaceQuiet reports whether no interface written in the workspace has a
// method of either name and, for a field, whether each struct of roots naming
// it is apart: the only one with its field names, and none with those it will
// have. It adds both to search.
func (a *Analysis) workspaceQuiet(roots []string, field bool, search *typeSearch) bool {
	written := a.written(roots, field)
	if written.requires {
		return false
	}
	if !field {
		return true
	}
	for _, names := range written.declaring {
		before := strings.Join(names, " ")
		names = slices.Clone(names)
		names[slices.Index(names, a.old)] = a.next
		after := strings.Join(names, " ")
		if written.structs[before] > 1 || written.structs[after] > 0 {
			return false
		}
		search.structs[before], search.structs[after] = true, true
	}
	// Without the declaration, nothing is known to be apart from it.
	return len(written.declaring) > 0
}

// written is what the syntax of the workspace says of the names of a member.
type written struct {
	// requires reports an interface with a method of either name, or a file
	// spelling one that cannot be parsed.
	requires bool
	// structs counts the struct types with a field of either name, by their
	// field names.
	structs map[string]int
	// declaring has the field names of those of roots with a field of the old
	// name.
	declaring [][]string
}

// written reads the files of the workspace spelling either name, counting the
// struct types only if field is set.
func (a *Analysis) written(roots []string, field bool) written {
	packages, _ := a.ws.all()
	out := written{structs: make(map[string]int)}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for path, p := range packages {
		root := slices.Contains(roots, path)
		for _, f := range p.files {
			if !bytes.Contains(f.data, []byte(a.old)) && !bytes.Contains(f.data, []byte(a.next)) {
				continue
			}
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				// The parse is kept for the type check.
				parsed := a.ws.parses.parse(f)
				required := parsed.err != nil || requires(parsed.file, a.old, a.next)
				var structs [][]string
				if field && !required {
					structs = structsNaming(parsed.file, a.old, a.next)
				}
				mu.Lock()
				defer mu.Unlock()
				out.requires = out.requires || required
				for _, names := range structs {
					out.structs[strings.Join(names, " ")]++
					if root && slices.Contains(names, a.old) {
						out.declaring = append(out.declaring, names)
					}
				}
			})
		}
	}
	wg.Wait()
	return out
}

// structsNaming returns the field names of every struct type written in file
// that has a field named one of names.
func structsNaming(file *ast.File, names ...string) [][]string {
	var out [][]string
	ast.Inspect(file, func(n ast.Node) bool {
		if t, ok := n.(*ast.StructType); ok {
			fields := fieldNames(t)
			if slices.ContainsFunc(fields, func(f string) bool { return slices.Contains(names, f) }) {
				out = append(out, fields)
			}
		}
		return true
	})
	return out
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

// dependenciesRely reports whether a dependency with a type search looks for,
// or one that cannot be read, is imported where a type of roots can be seen.
func (a *Analysis) dependenciesRely(roots []string, search *typeSearch) bool {
	dependencies, cgo := a.ws.dependencies(a.ws.closure(roots...))
	// A C struct can have the fields of a Go one, and no Go source says so.
	if cgo && len(search.structs) > 0 {
		return true
	}
	for _, path := range sortedKeys(dependencies) {
		pkg, err := a.src.Importer.ImportFrom(path, "", 0)
		if err != nil || !pkg.Complete() {
			// One that only excluded files import, such as a package for
			// another system, types no built code, and checking every
			// dependent would not read it either.
			if !dependencies[path] {
				continue
			}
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
// import, directly or through packages of the workspace, each with whether a
// file the configuration builds imports it, and whether any of them uses cgo. A
// dependency's type can arrive through a package that knows nothing of paths.
func (w *workspace) dependencies(paths map[string]bool) (imported map[string]bool, cgo bool) {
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
				case imp == "unsafe":
				case imp == "C":
					cgo = true
				case w.owns(imp):
					queue = append(queue, imp)
				default:
					out[imp] = out[imp] || !f.excluded
				}
			}
		}
	}
	return out, cgo
}

// typeSearch looks through types for an interface requiring a method of one
// of names, or a struct type whose field names are among structs.
type typeSearch struct {
	names   []string
	structs map[string]bool // field names, space-separated
	seen    map[types.Type]bool
	found   bool
}

func (s *typeSearch) walk(t types.Type) {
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

func (s *typeSearch) walkConstraints(params *types.TypeParamList) {
	for p := range params.TypeParams() {
		s.walk(p.Constraint())
	}
}

func (s *typeSearch) walkInterface(t *types.Interface) {
	for m := range t.Methods() {
		s.found = s.found || slices.Contains(s.names, m.Name())
		s.walk(m.Type())
	}
	for e := range t.EmbeddedTypes() {
		s.walk(e)
	}
}

func (s *typeSearch) walkComposite(t types.Type) {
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
		s.matchStruct(t)
		for f := range t.Fields() {
			s.walk(f.Type())
		}
	case *types.Union:
		for term := range t.Terms() {
			s.walk(term.Type())
		}
	}
}

func (s *typeSearch) matchStruct(t *types.Struct) {
	if len(s.structs) == 0 {
		return
	}
	names := make([]string, 0, t.NumFields())
	for f := range t.Fields() {
		names = append(names, f.Name())
	}
	s.found = s.found || s.structs[strings.Join(names, " ")]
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

// unclashed reports whether no type the renamed method is declared on, and
// none the renamed member is reached through, has a member of the new name, ambiguous ones included:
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
		for _, file := range u.asts {
			offsets := found.edits[a.prog.fset.PositionFor(file.FileStart, false).Filename]
			if len(offsets) > 0 && clashingKey(a.prog.fset, file, u.info, u.types, offsets, a.next) {
				return false
			}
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

// clashingKey reports whether a key of a composite literal of file, at one of
// offsets, is of a struct with a member named next. Since Go 1.27 a key can
// name a promoted field, which is not recorded as a selection.
func clashingKey(fset *token.FileSet, file *ast.File, info *types.Info, pkg *types.Package, offsets map[int]bool, next string) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return !found
		}
		t := info.TypeOf(lit)
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok || t == nil {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok && offsets[fset.PositionFor(key.Pos(), false).Offset] {
				obj, index, _ := types.LookupFieldOrMethod(t, true, pkg, next)
				found = found || obj != nil || index != nil
			}
		}
		return !found
	})
	return found
}
