package langfeat

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// extractAll offers to name the selected expression and use the name for
// every occurrence of it in the function.
//
// Unlike gopls, it is offered only when the value provably cannot differ
// between the occurrences.
func (c *actionContext) extractAll() {
	path := c.selectedExpr()
	if path == nil {
		return
	}
	plan, ok := c.planExtractAll(path)
	if !ok {
		return
	}
	text := strings.Join(strings.Fields(c.src(plan.expr)), " ")
	kind, what := KindExtractVariableAll, text
	if plan.constant {
		kind, what = KindExtractConstantAll, "const expression: "+text
	}
	title := fmt.Sprintf("Extract %d occurrences of %s", 1+len(plan.also), what)
	c.add(kind, title, func(context.Context) ([]FileChange, error) { return c.applyExtractVariable(&plan) })
}

// planExtractAll plans one declaration that replaces every occurrence of the
// expression path[0] in its function.
func (c *actionContext) planExtractAll(path []ast.Node) (extractVarPlan, bool) {
	none := extractVarPlan{}
	selected, fn, ok := c.repeatableSelection(path)
	if !ok {
		return none, false
	}
	value := c.info.Types[selected].Value
	found, ok := c.occurrences(fn.Body, selected)
	if !ok || len(found) < 2 {
		return none, false
	}
	before, ok := c.commonStatement(found)
	if !ok {
		return none, false
	}
	plan := extractVarPlan{expr: found[0], also: found[1:], constant: value != nil, before: before.first, results: 1}
	if plan.constant {
		// A constant cannot change; the names it uses must only exist yet.
		return plan, c.declaredBefore(plan.expr, before.first.Pos())
	}
	panics := c.mayPanic(selected)
	first := c.pathTo(found[0])
	if panics && !unconditional(first, before.first) || !c.hoistable(found[0], before.first, panics) {
		return none, false
	}
	return plan, c.unchanged(fn.Body, &before, found)
}

// repeatableSelection returns the expression path[0] and its function, if
// every occurrence of the expression there could stand for one value.
func (c *actionContext) repeatableSelection(path []ast.Node) (ast.Expr, *ast.FuncDecl, bool) {
	selected, ok := path[0].(ast.Expr)
	if !ok || !c.nameableValue(selected) || c.usesIota(selected) {
		return nil, nil, false
	}
	fn, _ := enclosing[*ast.FuncDecl](path)
	if fn == nil || fn.Body == nil || selected.Pos() < fn.Body.Pos() || jumps(fn.Body) {
		return nil, nil, false
	}
	return selected, fn, c.info.Types[selected].Value != nil || c.reevaluable(selected)
}

// jumps reports whether body contains a goto, which can run code in an order
// its layout does not show.
func jumps(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		b, ok := n.(*ast.BranchStmt)
		found = found || ok && b.Tok == token.GOTO
		return !found
	})
	return found
}

// occurrences returns the expressions in body equal to e, in source order; ok
// is false if one of them cannot be replaced by a variable.
func (c *actionContext) occurrences(body *ast.BlockStmt, e ast.Expr) (found []ast.Expr, ok bool) {
	ok = true
	want := c.info.TypeOf(e)
	constant := c.info.Types[e].Value != nil
	ast.Inspect(body, func(n ast.Node) bool {
		x, isExpr := n.(ast.Expr)
		if !isExpr || !c.sameExpr(x, e) {
			return true
		}
		path := c.pathTo(x)
		// A variable has one type; a constant takes each use's.
		ok = ok && len(path) > 1 && c.nameableValue(x) && replaceable(x, path[1]) && !c.isStored(path) &&
			(constant || types.Identical(c.info.TypeOf(x), want))
		found = append(found, x)
		return false
	})
	return found, ok
}

// pathTo returns n and the nodes enclosing it, innermost first.
func (c *actionContext) pathTo(n ast.Node) []ast.Node {
	path, _ := astutil.PathEnclosingInterval(c.file, n.Pos(), n.End())
	i := slices.Index(path, n)
	if i < 0 {
		return nil
	}
	return path[i:]
}

// stmtRange is the run of statements of one block that holds every
// occurrence.
type stmtRange struct{ first, last ast.Stmt }

// commonStatement returns the statements of the innermost block holding all
// of found that start and end them.
func (c *actionContext) commonStatement(found []ast.Expr) (stmtRange, bool) {
	path := c.pathTo(found[0])
	end := found[len(found)-1].End()
	for i := 1; i < len(path); i++ {
		body := statements(path[i])
		first, ok := path[i-1].(ast.Stmt)
		if !ok || isClause(first) || !slices.Contains(body, first) || path[i].End() < end {
			continue
		}
		for _, last := range body {
			if last.Pos() <= found[len(found)-1].Pos() && end <= last.End() {
				return stmtRange{first: first, last: last}, true
			}
		}
	}
	return stmtRange{}, false
}

// statements returns the statement list n holds, nil if none.
func statements(n ast.Node) []ast.Stmt {
	switch n := n.(type) {
	case *ast.BlockStmt:
		return n.List
	case *ast.CaseClause:
		return n.Body
	case *ast.CommClause:
		return n.Body
	}
	return nil
}

// unconditional reports whether path[0] is evaluated whenever stmt, which
// encloses it, runs.
func unconditional(path []ast.Node, stmt ast.Stmt) bool {
	for i := 1; i < len(path) && path[i-1] != ast.Node(stmt); i++ {
		switch path[i].(type) {
		case *ast.BlockStmt, *ast.FuncLit, *ast.CaseClause, *ast.CommClause:
			return false
		}
		if changesEvaluation(path, i, true) {
			return false
		}
	}
	return true
}

// unchanged reports whether no variable found reads is assigned while the one
// declaration stands for them.
func (c *actionContext) unchanged(body *ast.BlockStmt, run *stmtRange, found []ast.Expr) bool {
	reads := map[*types.Var]bool{}
	ast.Inspect(found[0], func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if v, ok := c.info.Uses[id].(*types.Var); ok && !v.IsField() {
				reads[v] = true
			}
		}
		return true
	})
	// Only a local variable nobody else holds is out of others' reach.
	if !c.stable(found[0]) || !c.localOnly(found[0]) {
		return false
	}
	from, to := run.first.Pos(), run.last.End()
	// A function literal runs when it is called, so that a write anywhere may
	// come between the declaration and its use.
	if slices.ContainsFunc(found, c.inFuncLit) {
		from, to = body.Pos(), body.End()
	}
	written := false
	mutations(c.info, body, func(v *types.Var, at token.Pos) {
		written = written || reads[v] && from <= at && at < to
	}, func(*types.Var, token.Pos) {})
	return !written
}

func (c *actionContext) inFuncLit(n ast.Expr) bool {
	lit, _ := enclosing[*ast.FuncLit](c.pathTo(n))
	return lit != nil
}

// reevaluable reports whether evaluating e again, with the same values in the
// variables it names, does nothing and gives the same value. It admits only
// what reads no storage shared through a pointer, slice or map.
func (c *actionContext) reevaluable(e ast.Expr) bool {
	if tv := c.info.Types[e]; tv.Value != nil || tv.IsType() || tv.IsNil() {
		return true
	}
	switch e := e.(type) {
	case *ast.Ident:
		return true
	case *ast.ParenExpr:
		return c.reevaluable(e.X)
	case *ast.UnaryExpr:
		return e.Op != token.ARROW && e.Op != token.AND && c.reevaluable(e.X)
	case *ast.BinaryExpr:
		return c.allReevaluable(e.X, e.Y)
	case *ast.SelectorExpr:
		return c.reevaluableSelector(e)
	case *ast.IndexExpr:
		return c.isArrayOrString(e.X) && c.allReevaluable(e.X, e.Index)
	case *ast.CallExpr:
		return c.reevaluableCall(e)
	}
	return false
}

func (c *actionContext) allReevaluable(exprs ...ast.Expr) bool {
	return !slices.ContainsFunc(exprs, func(e ast.Expr) bool { return !c.reevaluable(e) })
}

// reevaluableSelector admits qualified constants and functions, and fields of
// a struct value.
func (c *actionContext) reevaluableSelector(e *ast.SelectorExpr) bool {
	sel, ok := c.info.Selections[e]
	if !ok {
		// A qualified name: another package may assign its variables.
		_, variable := c.info.Uses[e.Sel].(*types.Var)
		return !variable
	}
	return sel.Kind() == types.FieldVal && !sel.Indirect() && !isPointer(c.info.TypeOf(e.X)) && c.reevaluable(e.X)
}

func (c *actionContext) isArrayOrString(e ast.Expr) bool {
	switch u := c.info.TypeOf(e).Underlying().(type) {
	case *types.Array:
		return true
	case *types.Basic:
		return u.Info()&types.IsString != 0
	}
	return false
}

// reevaluableCall admits conversions between basic types and the builtins that
// read only their arguments' own values.
func (c *actionContext) reevaluableCall(call *ast.CallExpr) bool {
	if !c.allReevaluable(call.Args...) {
		return false
	}
	tv := c.info.Types[call.Fun]
	if tv.IsType() {
		// A conversion from a slice reads its elements.
		if len(call.Args) != 1 {
			return false
		}
		_, to := underlyingAs[*types.Basic](tv.Type)
		_, from := underlyingAs[*types.Basic](c.info.TypeOf(call.Args[0]))
		return to && from
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok || !tv.IsBuiltin() {
		return false
	}
	switch id.Name {
	case builtinMin, builtinMax, builtinReal, builtinImag, builtinComplex:
		return true
	case builtinLen, builtinCap:
		// A map's or channel's length changes under the same value.
		switch c.info.TypeOf(call.Args[0]).Underlying().(type) {
		case *types.Slice, *types.Array, *types.Basic:
			return true
		}
	}
	return false
}

// mayPanic reports whether evaluating e, which reevaluable admits, can panic.
func (c *actionContext) mayPanic(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			found = found || c.operationMayPanic(n)
		case *ast.IndexExpr:
			_, array := underlyingAs[*types.Array](c.info.TypeOf(n.X))
			found = found || !array || c.info.Types[n.Index].Value == nil
		}
		return !found
	})
	return found
}

func (c *actionContext) operationMayPanic(e *ast.BinaryExpr) bool {
	variable := c.info.Types[e.Y].Value == nil
	switch e.Op {
	case token.QUO, token.REM:
		// A type parameter may stand for an integer.
		b, ok := underlyingAs[*types.Basic](c.info.TypeOf(e))
		return variable && (!ok || b.Info()&types.IsInteger != 0)
	case token.SHL, token.SHR:
		b, ok := underlyingAs[*types.Basic](c.info.TypeOf(e.Y))
		return variable && (!ok || b.Info()&types.IsUnsigned == 0)
	case token.EQL, token.NEQ:
		// Comparing interfaces holding an uncomparable type panics.
		if c.info.Types[e.X].IsNil() || c.info.Types[e.Y].IsNil() {
			return false
		}
		switch c.info.TypeOf(e.X).Underlying().(type) {
		case *types.Basic, *types.Pointer, *types.Chan:
			return false
		}
		return true
	}
	return false
}

// sameExpr reports whether a and b, parentheses aside, apply the same
// operations to the same objects.
func (c *actionContext) sameExpr(a, b ast.Expr) bool {
	a, b = ast.Unparen(a), ast.Unparen(b)
	switch a := a.(type) {
	case *ast.Ident:
		b, ok := b.(*ast.Ident)
		return ok && c.info.Uses[a] != nil && c.info.Uses[a] == c.info.Uses[b]
	case *ast.BasicLit:
		b, ok := b.(*ast.BasicLit)
		return ok && a.Kind == b.Kind && a.Value == b.Value
	}
	return c.sameOperation(a, b)
}

// sameOperation is sameExpr for the expressions with operands.
func (c *actionContext) sameOperation(a, b ast.Expr) bool {
	switch a := a.(type) {
	case *ast.UnaryExpr:
		b, ok := b.(*ast.UnaryExpr)
		return ok && a.Op == b.Op && c.sameExpr(a.X, b.X)
	case *ast.BinaryExpr:
		b, ok := b.(*ast.BinaryExpr)
		return ok && a.Op == b.Op && c.sameExprs(a.X, a.Y, b.X, b.Y)
	case *ast.SelectorExpr:
		b, ok := b.(*ast.SelectorExpr)
		return ok && c.info.Uses[a.Sel] == c.info.Uses[b.Sel] && c.sameExpr(a.X, b.X)
	case *ast.IndexExpr:
		b, ok := b.(*ast.IndexExpr)
		return ok && c.sameExprs(a.X, a.Index, b.X, b.Index)
	case *ast.CallExpr:
		b, ok := b.(*ast.CallExpr)
		return ok && c.sameCall(a, b)
	}
	return false
}

// sameExprs compares a pair of operands with another.
func (c *actionContext) sameExprs(a1, a2, b1, b2 ast.Expr) bool {
	return c.sameExpr(a1, b1) && c.sameExpr(a2, b2)
}

func (c *actionContext) sameCall(a, b *ast.CallExpr) bool {
	fa, fb := c.info.Types[a.Fun], c.info.Types[b.Fun]
	if fa.IsType() || fb.IsType() {
		if !fa.IsType() || !fb.IsType() || !types.Identical(fa.Type, fb.Type) {
			return false
		}
	} else if !c.sameExpr(a.Fun, b.Fun) {
		return false
	}
	return a.Ellipsis.IsValid() == b.Ellipsis.IsValid() && slices.EqualFunc(a.Args, b.Args, c.sameExpr)
}
