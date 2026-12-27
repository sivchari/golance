package rename

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

// localSafe reports whether renaming the local obj, referred to by refs,
// leaves every identifier denoting what it did, which its scopes decide: the
// new name must not be declared beside it, a nearer declaration of that name
// must not capture a reference to it, and it must not capture a reference to
// anything farther.
func (d *direct) localSafe(obj types.Object, refs []*ast.Ident) bool {
	scope := obj.Parent()
	if scope.Lookup(d.next) != nil {
		return false
	}
	// A local type may name embedded fields, which are members.
	if _, isType := obj.(*types.TypeName); isType && d.embedded(d.old) {
		return false
	}
	file := d.fileAt(obj.Pos())
	if file == nil {
		return false
	}
	top := d.cp.Info.Scopes[file]
	if top == nil {
		return false
	}
	return !d.captured(top, obj, refs) && !d.captures(file, obj) && d.returnsKept(top, file, obj) && d.repeatsKept(top, file, obj)
}

func (d *direct) fileAt(pos token.Pos) *ast.File {
	for _, f := range d.cp.Files {
		if f.FileStart <= pos && pos < f.FileEnd {
			return f
		}
	}
	return nil
}

// within reports whether s is outer or nested in it.
func within(s, outer *types.Scope) bool {
	for ; s != nil; s = s.Parent() {
		if s == outer {
			return true
		}
	}
	return false
}

// captured reports whether a declaration of the new name nearer to a
// reference than the object's would take it over.
func (d *direct) captured(file *types.Scope, obj types.Object, refs []*ast.Ident) bool {
	return slices.ContainsFunc(refs, func(id *ast.Ident) bool { return d.declaredBetween(file, obj, id.Pos()) })
}

// captures reports whether obj under its new name would take over a reference
// to something declared farther out.
func (d *direct) captures(file *ast.File, renamed types.Object) bool {
	scope := renamed.Parent()
	outside := outsideScopes(file)
	for id, obj := range d.cp.Info.Uses {
		if id.Name != d.next || outside[id] || !scoped(obj) || !scope.Contains(id.Pos()) {
			continue
		}
		// A declaration within the object's scope stays nearer than it.
		if obj.Pkg() == d.cp.Package && within(obj.Parent(), scope) {
			continue
		}
		if d.visible(renamed, id.Pos()) {
			return true
		}
	}
	return false
}

// outsideScopes returns the identifiers of file that the scope they stand in
// does not resolve: selections, and the type a method's receiver names, which
// its type parameters do not hide.
func outsideScopes(file *ast.File) map[*ast.Ident]bool {
	out := make(map[*ast.Ident]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.SelectorExpr:
			out[t.Sel] = true
		case *ast.FuncDecl:
			if t.Recv != nil && len(t.Recv.List) > 0 {
				if base := baseType(t.Recv.List[0].Type); base != nil {
					out[base] = true
				}
			}
		}
		return true
	})
	return out
}

// baseType returns the name of the type a receiver written as e is of.
func baseType(e ast.Expr) *ast.Ident {
	for {
		switch t := e.(type) {
		case *ast.Ident:
			return t
		case *ast.StarExpr:
			e = t.X
		case *ast.ParenExpr:
			e = t.X
		case *ast.IndexExpr:
			e = t.X
		case *ast.IndexListExpr:
			e = t.X
		default:
			return nil
		}
	}
}

// visible reports whether obj's declaration has taken effect at pos.
func (d *direct) visible(obj types.Object, pos token.Pos) bool {
	_, found := obj.Parent().LookupParent(d.old, pos)
	return found == obj
}

// scoped reports whether obj is referred to through scopes, which a field, a
// method and a label are not.
func scoped(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Var:
		return !o.IsField()
	case *types.Func:
		return o.Signature().Recv() == nil
	case *types.Label:
		return false
	}
	return true
}

// returnsKept reports whether every return without values in file still sees
// the named results it returns: a compile error no identifier shows.
func (d *direct) returnsKept(top *types.Scope, file *ast.File, renamed types.Object) bool {
	kept := true
	var walk func(n ast.Node, results []types.Object)
	walk = func(n ast.Node, results []types.Object) {
		ast.Inspect(n, func(n ast.Node) bool {
			switch t := n.(type) {
			case *ast.FuncDecl:
				if t.Body != nil {
					walk(t.Body, d.results(t.Type))
				}
				return false
			case *ast.FuncLit:
				walk(t.Body, d.results(t.Type))
				return false
			case *ast.ReturnStmt:
				if len(t.Results) == 0 {
					kept = kept && !slices.ContainsFunc(results, func(r types.Object) bool { return d.seenAt(top, renamed, r, t.Pos()) != r })
				}
			}
			return kept
		})
	}
	walk(file, nil)
	return kept
}

// results returns the named results of a function of type t.
func (d *direct) results(t *ast.FuncType) []types.Object {
	var out []types.Object
	if t.Results == nil {
		return nil
	}
	for _, field := range t.Results.List {
		for _, name := range field.Names {
			if obj := d.cp.Info.Defs[name]; obj != nil && name.Name != "_" {
				out = append(out, obj)
			}
		}
	}
	return out
}

// seenAt returns what the name obj has once renamed is renamed denotes at pos.
func (d *direct) seenAt(top *types.Scope, renamed, obj types.Object, pos token.Pos) types.Object {
	name := obj.Name()
	if obj == renamed {
		name = d.next
	}
	for s := top.Innermost(pos); s != nil; s = s.Parent() {
		if s == renamed.Parent() && name == d.next && d.visible(renamed, pos) {
			return renamed
		}
		found, other := s.LookupParent(name, pos)
		if found == s && other != renamed {
			return other
		}
	}
	return nil
}

// repeatsKept reports whether the constants of file that repeat the
// expression before them keep its meaning: its identifiers are resolved again
// where each of them stands, which nothing records.
func (d *direct) repeatsKept(top *types.Scope, file *ast.File, obj types.Object) bool {
	kept := true
	ast.Inspect(file, func(n ast.Node) bool {
		g, ok := n.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST || !repeats(g) {
			return kept
		}
		refers, takes := spells(g, d.old), spells(g, d.next)
		for _, s := range g.Specs {
			if v, ok := s.(*ast.ValueSpec); !ok || len(v.Values) > 0 {
				continue
			}
			pos := s.Pos()
			// The new name there would be taken over, or taken from.
			takenOver := takes && obj.Parent().Contains(pos) && d.visible(obj, pos) && !d.declaredBetween(top, obj, pos)
			kept = kept && !takenOver && (!refers || !d.declaredBetween(top, obj, pos))
		}
		return kept
	})
	return kept
}

// declaredBetween reports whether a declaration of the new name nearer to pos
// than obj's is in effect there.
func (d *direct) declaredBetween(top *types.Scope, obj types.Object, pos token.Pos) bool {
	inner := top.Innermost(pos)
	if inner == nil {
		return false
	}
	found, _ := inner.LookupParent(d.next, pos)
	return found != nil && found != obj.Parent() && within(found, obj.Parent())
}

// repeats reports whether a constant of g has no expression of its own.
func repeats(g *ast.GenDecl) bool {
	return slices.ContainsFunc(g.Specs, func(s ast.Spec) bool {
		v, ok := s.(*ast.ValueSpec)
		return ok && len(v.Values) == 0
	})
}

// spells reports whether an expression or type of g's constants has one of the
// names.
func spells(g *ast.GenDecl, names ...string) bool {
	found := false
	for _, s := range g.Specs {
		v, ok := s.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, e := range append([]ast.Expr{v.Type}, v.Values...) {
			if e == nil {
				continue
			}
			ast.Inspect(e, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				found = found || ok && slices.Contains(names, id.Name)
				return !found
			})
		}
	}
	return found
}
