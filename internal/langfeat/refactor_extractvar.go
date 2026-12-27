package langfeat

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// trimmedSelection returns the selection without surrounding white space.
func (c *actionContext) trimmedSelection() (start, end token.Pos) {
	from, to := c.off(c.start), c.off(c.end)
	for from < to && isSpace(c.text[from]) {
		from++
	}
	for to > from && isSpace(c.text[to-1]) {
		to--
	}
	return c.tf.Pos(from), c.tf.Pos(to)
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// selectedExpr returns the path to the expression the selection covers
// exactly, or nil.
func (c *actionContext) selectedExpr() []ast.Node {
	start, end := c.trimmedSelection()
	if start == end {
		return nil
	}
	for i, n := range c.path {
		if _, ok := n.(ast.Expr); ok && n.Pos() == start && n.End() == end {
			return c.path[i:]
		}
	}
	return nil
}

// extractVariable offers to name the selected expression.
func (c *actionContext) extractVariable() {
	path := c.selectedExpr()
	if path == nil {
		return
	}
	plan, ok := c.planExtractVariable(path)
	if !ok {
		return
	}
	kind, title := KindExtractVariable, "Extract variable"
	if plan.constant {
		kind, title = KindExtractConstant, "Extract constant"
	}
	c.add(kind, title, func(context.Context) ([]FileChange, error) { return c.applyExtractVariable(&plan) })
}

type extractVarPlan struct {
	expr ast.Expr
	// also holds further occurrences of expr to replace.
	also     []ast.Expr
	constant bool
	// before is the statement or declaration the new one precedes.
	before   ast.Node
	topLevel bool
	// results is the number of values expr yields.
	results int
}

func (c *actionContext) planExtractVariable(path []ast.Node) (extractVarPlan, bool) {
	expr, ok := path[0].(ast.Expr)
	if !ok || !c.nameableValue(expr) {
		return extractVarPlan{}, false
	}
	tv := c.info.Types[expr]
	if c.movesIota(path) {
		return extractVarPlan{}, false
	}
	plan := extractVarPlan{expr: expr, constant: tv.Value != nil, results: 1}
	if tuple, ok := tv.Type.(*types.Tuple); ok {
		plan.results = tuple.Len()
	}
	if len(path) < 2 || c.isStored(path) || plan.results == 0 {
		return extractVarPlan{}, false
	}
	if !replaceable(expr, path[1]) {
		return extractVarPlan{}, false
	}
	effects := !c.sideEffectFree(expr)
	if !c.placeDeclaration(&plan, path, effects) {
		return extractVarPlan{}, false
	}
	if !plan.topLevel && !c.hoistable(expr, plan.before, effects) {
		return extractVarPlan{}, false
	}
	return plan, true
}

// movesIota reports whether naming the expression at path[0] elsewhere would
// change what iota means in it. iota counts the lines of its declaration and
// a new one starts over, so only the first line keeps its value, and only if
// the line below does not repeat the expression.
func (c *actionContext) movesIota(path []ast.Node) bool {
	expr, ok := path[0].(ast.Expr)
	if !ok || !c.usesIota(expr) {
		return false
	}
	for i := range len(path) - 1 {
		spec, isValue := path[i].(*ast.ValueSpec)
		decl, inDecl := path[i+1].(*ast.GenDecl)
		if !isValue || !inDecl {
			continue
		}
		if decl.Specs[0] != ast.Spec(spec) {
			return true
		}
		if len(decl.Specs) == 1 {
			return false
		}
		next, ok := decl.Specs[1].(*ast.ValueSpec)
		return !ok || len(next.Values) == 0
	}
	return true
}

// usesIota reports whether e reads the iota of a declaration around it.
func (c *actionContext) usesIota(e ast.Expr) bool {
	universe := types.Universe.Lookup("iota")
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GenDecl:
			// A constant declaration inside e moves along with it.
			return n.Tok != token.CONST
		case *ast.Ident:
			found = found || c.info.Uses[n] == universe
		}
		return !found
	})
	return found
}

// instantiatedByUse reports whether e names a generic function whose type
// arguments come from how it is used here.
func (c *actionContext) instantiatedByUse(e ast.Expr) bool {
	var id *ast.Ident
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	}
	_, generic := c.info.Instances[id]
	return generic
}

// nameableValue reports whether e is a value that means the same on its own,
// away from its context.
func (c *actionContext) nameableValue(e ast.Expr) bool {
	tv, ok := c.info.Types[e]
	if !ok || !tv.IsValue() || tv.Type == nil || usableType(tv.Type) == nil || tv.HasOk() {
		return false
	}
	// An element whose type is elided only has one inside its literal.
	if lit, ok := ast.Unparen(e).(*ast.CompositeLit); ok && lit.Type == nil {
		return false
	}
	return !c.instantiatedByUse(e)
}

// hoistable reports whether e yields the same when evaluated just before
// stmt: what it reads is declared by then, stmt does not change it first and,
// if anything run ahead of e could, nothing does.
func (c *actionContext) hoistable(e ast.Expr, stmt ast.Node, effects bool) bool {
	if !c.declaredBefore(e, stmt.Pos()) || c.assignedBefore(e, stmt) {
		return false
	}
	// Only a local variable nobody else holds is out of a call's reach.
	shared := effects || !c.stable(e) || !c.localOnly(e)
	return !shared || !c.effectsBefore(e, stmt)
}

// assignedBefore reports whether stmt assigns to a variable e reads ahead of
// reaching e, as the init statement of an if or a switch can.
func (c *actionContext) assignedBefore(e ast.Expr, stmt ast.Node) bool {
	reads := map[*types.Var]bool{}
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if v, ok := c.info.Uses[id].(*types.Var); ok {
				reads[v] = true
			}
		}
		return true
	})
	found := false
	note := func(v *types.Var, at token.Pos) { found = found || reads[v] && at < e.Pos() }
	mutations(c.info, stmt, note, func(*types.Var, token.Pos) {})
	return found
}

// replaceable reports whether a variable may stand where expr does, under
// parent.
func replaceable(expr ast.Expr, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.ExprStmt:
		// The new variables would be unused.
		return false
	case *ast.GoStmt:
		return p.Call != expr
	case *ast.DeferStmt:
		return p.Call != expr
	case *ast.KeyValueExpr:
		_, isIdent := expr.(*ast.Ident)
		return p.Key != expr || !isIdent
	case *ast.SelectorExpr:
		return p.Sel != expr
	}
	return true
}

// placeDeclaration finds where the declaration for plan's expression goes.
// It fails if moving the evaluation there would change how often, or
// whether, it happens.
func (c *actionContext) placeDeclaration(plan *extractVarPlan, path []ast.Node, effects bool) bool {
	for i := 1; i < len(path); i++ {
		child := path[i-1]
		if changesEvaluation(path, i, effects) {
			return false
		}
		if _, ok := path[i].(*ast.File); ok {
			decl, isDecl := child.(*ast.GenDecl)
			plan.before, plan.topLevel = decl, true
			return isDecl && plan.results == 1
		}
		stmt, ok := child.(ast.Stmt)
		if !ok || isClause(stmt) {
			continue
		}
		switch path[i].(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			plan.before = stmt
			return true
		}
	}
	return false
}

// changesEvaluation reports whether moving path[i-1] out of path[i] would
// change how often, or whether, it is evaluated; effects means that shows.
func changesEvaluation(path []ast.Node, i int, effects bool) bool {
	child := path[i-1]
	switch n := path[i].(type) {
	case *ast.BinaryExpr:
		return (n.Op == token.LAND || n.Op == token.LOR) && n.Y == child && effects
	case *ast.ForStmt:
		return child == n.Post || child == n.Cond
	case *ast.IfStmt:
		outer, ok := path[i+1].(*ast.IfStmt)
		return ok && outer.Else == n && effects
	case *ast.CaseClause:
		return effects && slices.ContainsFunc(n.List, func(e ast.Expr) bool { return ast.Node(e) == child })
	case *ast.CommClause:
		return child == n.Comm
	}
	return false
}

// declaredBefore reports whether every local name e refers to is already
// declared at pos, or is declared within e.
func (c *actionContext) declaredBefore(e ast.Expr, pos token.Pos) bool {
	ok := true
	ast.Inspect(e, func(n ast.Node) bool {
		id, isIdent := n.(*ast.Ident)
		if !isIdent {
			return true
		}
		obj := c.info.Uses[id]
		if obj == nil || !isLocal(obj) {
			return true
		}
		if v, isVar := obj.(*types.Var); isVar && v.IsField() {
			return true
		}
		if at := obj.Pos(); at >= pos && (at < e.Pos() || at >= e.End()) {
			ok = false
		}
		return true
	})
	return ok
}

// effectsBefore reports whether stmt calls or receives something that
// completes before e is evaluated.
func (c *actionContext) effectsBefore(e ast.Expr, stmt ast.Node) bool {
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if found || n == nil || n.Pos() >= e.Pos() {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if n.End() > e.Pos() {
			return true
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			if !c.pureCall(n) {
				found = true
			}
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				found = true
			}
		}
		return true
	})
	return found
}

// pureCall reports whether call is a conversion or a builtin without
// effects.
func (c *actionContext) pureCall(call *ast.CallExpr) bool {
	tv := c.info.Types[call.Fun]
	if tv.IsType() {
		return true
	}
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && tv.IsBuiltin() {
		return slices.Contains([]string{builtinLen, builtinCap, builtinMake, builtinNew, builtinReal, builtinImag, builtinComplex, builtinMin, builtinMax}, id.Name)
	}
	return false
}

// isStored reports whether the expression path[0] is used as a storage
// location, so that a copy of it would not behave the same.
func (c *actionContext) isStored(path []ast.Node) bool {
	cur, ok := path[0].(ast.Expr)
	for i := 1; ok && i < len(path); i++ {
		if !c.partOf(cur, path[i]) {
			return c.storedIn(cur, path[i])
		}
		cur, ok = path[i].(ast.Expr)
	}
	return false
}

// partOf reports whether parent denotes cur itself or a part of cur's own
// storage.
func (c *actionContext) partOf(cur ast.Expr, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.ParenExpr:
		return true
	case *ast.SelectorExpr:
		sel, ok := c.info.Selections[p]
		method := ok && sel.Kind() == types.MethodVal
		return p.X == cur && !method && !isPointer(c.info.TypeOf(cur))
	case *ast.IndexExpr:
		_, array := underlyingAs[*types.Array](c.info.TypeOf(cur))
		return p.X == cur && array
	}
	return false
}

// storedIn reports whether parent writes to cur or takes its address.
func (c *actionContext) storedIn(cur ast.Expr, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.SelectorExpr:
		sel, ok := c.info.Selections[p]
		method := ok && sel.Kind() == types.MethodVal
		return p.X == cur && method && pointerReceiver(sel.Obj()) && !isPointer(c.info.TypeOf(cur))
	case *ast.SliceExpr:
		_, array := underlyingAs[*types.Array](c.info.TypeOf(cur))
		return p.X == cur && array
	case *ast.UnaryExpr:
		_, composite := ast.Unparen(cur).(*ast.CompositeLit)
		return p.Op == token.AND && !composite
	}
	return assigns(parent, cur)
}

// assigns reports whether n stores into cur.
func assigns(n ast.Node, cur ast.Expr) bool {
	switch n := n.(type) {
	case *ast.AssignStmt:
		return slices.Contains(n.Lhs, cur)
	case *ast.IncDecStmt:
		return true
	case *ast.RangeStmt:
		return n.Key == cur || n.Value == cur
	case *ast.ValueSpec:
		id, ok := cur.(*ast.Ident)
		return ok && slices.Contains(n.Names, id)
	}
	return false
}

func isPointer(t types.Type) bool {
	_, ok := underlyingAs[*types.Pointer](t)
	return ok
}

func pointerReceiver(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	recv := fn.Signature().Recv()
	return recv != nil && isPointer(recv.Type())
}

func (c *actionContext) applyExtractVariable(plan *extractVarPlan) ([]FileChange, error) {
	imports := c.imports()
	base := "newVar"
	if plan.constant {
		base = "newConst"
	}
	taken := map[string]bool{}
	names := make([]string, plan.results)
	for i := range names {
		names[i] = c.freshName(base, plan.expr.Pos(), taken)
		taken[names[i]] = true
	}
	lhs := strings.Join(names, ", ")
	value := c.src(plan.expr)

	var decl string
	switch {
	case plan.constant:
		decl = "const " + lhs + " = " + value
	case c.takesContextType(plan.expr):
		t, err := imports.typeString(c.info.TypeOf(plan.expr))
		if err != nil {
			return nil, err
		}
		decl = "var " + lhs + " " + t + " = " + value
	case plan.topLevel:
		decl = "var " + lhs + " = " + value
	default:
		decl = lhs + " := " + value
	}
	separator := "\n" + c.lineIndent(plan.before.Pos())
	at := plan.before.Pos()
	if plan.topLevel {
		separator = "\n\n"
		if decl, ok := plan.before.(*ast.GenDecl); ok && decl.Doc != nil {
			at = decl.Doc.Pos()
		}
	}
	edits := []Edit{c.edit(at, at, decl+separator)}
	for _, e := range append([]ast.Expr{plan.expr}, plan.also...) {
		edits = append(edits, c.edit(e.Pos(), e.End(), lhs))
	}
	return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
}

// takesContextType reports whether e is untyped by itself, so that its type
// came from its context and ":=" would not preserve it.
func (c *actionContext) takesContextType(e ast.Expr) bool {
	t := c.info.TypeOf(e)
	switch e := ast.Unparen(e).(type) {
	case *ast.BinaryExpr:
		switch e.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return !types.Identical(types.Default(t), types.Typ[types.Bool])
		case token.SHL, token.SHR:
			return c.info.Types[e.X].Value != nil
		}
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			return c.takesContextType(e.X)
		}
	}
	return false
}

// freshName returns base, or base followed by a number, such that the name
// is unused both by the declaration holding pos and in every scope visible
// there.
func (c *actionContext) freshName(base string, pos token.Pos, taken map[string]bool) string {
	used := map[string]bool{}
	for _, d := range c.file.Decls {
		if d.Pos() <= pos && pos < d.End() {
			used = namesIn(d)
		}
	}
	name := base
	for i := 1; used[name] || taken[name] || c.lookup(name, pos) != nil || token.IsKeyword(name); i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	return name
}

// stable reports whether no local variable e reads can be changed through a
// pointer or a function literal.
func (c *actionContext) stable(e ast.Expr) bool {
	ok := true
	ast.Inspect(e, func(n ast.Node) bool {
		id, isIdent := n.(*ast.Ident)
		if !isIdent {
			return true
		}
		if v, isVar := c.info.Uses[id].(*types.Var); isVar && !v.IsField() {
			if isLocal(v) && c.aliased(v) {
				ok = false
			}
		}
		return true
	})
	return ok
}

// localOnly reports whether e reads no package-level variable.
func (c *actionContext) localOnly(e ast.Expr) bool {
	ok := true
	ast.Inspect(e, func(n ast.Node) bool {
		if id, isIdent := n.(*ast.Ident); isIdent {
			if v, isVar := c.info.Uses[id].(*types.Var); isVar && !v.IsField() && !isLocal(v) {
				ok = false
			}
		}
		return true
	})
	return ok
}

// aliased reports whether v's address is taken or a function literal assigns
// to it.
func (c *actionContext) aliased(v *types.Var) bool {
	found := false
	mutations(c.info, c.file, func(*types.Var, token.Pos) {}, func(w *types.Var, _ token.Pos) { found = found || w == v })
	ast.Inspect(c.file, func(n ast.Node) bool {
		lit, ok := n.(*ast.FuncLit)
		if ok && (v.Pos() < lit.Pos() || v.Pos() >= lit.End()) {
			mutations(c.info, lit, func(w *types.Var, _ token.Pos) { found = found || w == v }, func(*types.Var, token.Pos) {})
		}
		return !found
	})
	return found
}
