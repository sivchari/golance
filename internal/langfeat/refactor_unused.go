package langfeat

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
)

// mentionedElsewhere reports whether file refers to the variable id declares
// anywhere else. An unused variable's other mentions are assignments to it,
// which blanking the declaration alone would leave undefined.
func mentionedElsewhere(file *ast.File, id *ast.Ident) bool {
	if id.Obj == nil {
		return false
	}
	found := false
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.KeyValueExpr:
			// A key naming the variable would use it, so this one names a
			// field, which the parser cannot tell apart.
			ast.Inspect(n.Value, visit)
			return false
		case *ast.Ident:
			found = found || n != id && n.Obj == id.Obj
		}
		return !found
	}
	ast.Inspect(file, visit)
	return found
}

// typeSwitchGuard returns the assignment of path's "switch x := y.(type)"
// when path[0] is its x.
func typeSwitchGuard(path []ast.Node) (*ast.AssignStmt, bool) {
	if len(path) < 3 {
		return nil, false
	}
	assign, ok := path[1].(*ast.AssignStmt)
	if !ok {
		return nil, false
	}
	sw, ok := path[2].(*ast.TypeSwitchStmt)
	return assign, ok && sw.Assign == assign
}

// blanking collects the edits replacing every assignment to an unused
// variable with one to the blank identifier.
type blanking struct {
	c     *actionContext
	decl  *ast.Ident
	v     *types.Var
	edits []Edit
	// unsafe is set by an assignment that cannot be rewritten.
	unsafe bool
}

// blankVariable offers to replace an unused variable that is still assigned
// to with the blank identifier everywhere, keeping what is evaluated.
func (c *actionContext) blankVariable(site diagnosticSite, id *ast.Ident, v *types.Var) {
	b := &blanking{c: c, decl: id, v: v}
	ast.Inspect(c.file, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.ValueSpec:
			b.blankNames(s.Names)
		case *ast.AssignStmt:
			b.assign(s)
		case *ast.RangeStmt:
			b.rangeClause(s)
		}
		return true
	})
	if !b.unsafe && len(b.edits) > 0 {
		c.fixNow(site, "Remove unused variable "+id.Name, b.edits...)
	}
}

// is reports whether e names the variable being removed.
func (b *blanking) is(e ast.Expr) bool {
	id, ok := ast.Unparen(e).(*ast.Ident)
	return ok && (id == b.decl || b.c.info.Uses[id] == b.v)
}

func (b *blanking) blank(e ast.Expr) {
	b.edits = append(b.edits, b.c.edit(e.Pos(), e.End(), "_"))
}

func (b *blanking) blankNames(names []*ast.Ident) {
	if i := slices.Index(names, b.decl); i >= 0 {
		b.blank(names[i])
	}
}

// declaresOther reports whether any of exprs declares a variable other than
// the one being removed, which ":=" needs at least one of.
func (b *blanking) declaresOther(exprs ...ast.Expr) bool {
	return slices.ContainsFunc(exprs, func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id != b.decl && id.Name != "_" && b.c.info.Defs[id] != nil
	})
}

// assignable reports whether "_ = e" compiles, which it does not for a value
// that took its type from the variable.
func (b *blanking) assignable(e ast.Expr) bool {
	tv := b.c.info.Types[e]
	if tv.IsNil() {
		return false
	}
	if tv.Value != nil && tv.Value.Kind() == constant.Int {
		_, exact := constant.Int64Val(tv.Value)
		return exact
	}
	return true
}

func (b *blanking) assign(s *ast.AssignStmt) {
	i := slices.IndexFunc(s.Lhs, b.is)
	if i < 0 {
		return
	}
	if len(s.Lhs) == len(s.Rhs) && !b.assignable(s.Rhs[i]) {
		b.unsafe = true
		return
	}
	// "x += y" reads x, so it does not occur for a variable reported as
	// unused; it could not be rewritten by blanking x.
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		b.unsafe = true
		return
	}
	b.blank(s.Lhs[i])
	if s.Tok == token.DEFINE && !b.declaresOther(s.Lhs...) {
		b.edits = append(b.edits, b.c.edit(s.TokPos, s.TokPos+token.Pos(len(":=")), "="))
	}
}

func (b *blanking) rangeClause(s *ast.RangeStmt) {
	var clause []ast.Expr
	for _, e := range []ast.Expr{s.Key, s.Value} {
		if e != nil {
			clause = append(clause, e)
		}
	}
	i := slices.IndexFunc(clause, b.is)
	if i < 0 {
		return
	}
	b.blank(clause[i])
	if s.Tok == token.DEFINE && !b.declaresOther(clause...) {
		b.edits = append(b.edits, b.c.edit(s.TokPos, s.TokPos+token.Pos(len(":=")), "="))
	}
}
