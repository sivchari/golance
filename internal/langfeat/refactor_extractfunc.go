package langfeat

import (
	"bytes"
	"context"
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// selection is a run of whole statements chosen for extraction.
type selection struct {
	stmts []ast.Stmt
	// from and to bound the statements and the comments selected with
	// them.
	from, to token.Pos
	decl     *ast.FuncDecl
	// funcType is that of the innermost function around the statements.
	funcType *ast.FuncType
	// path holds the nodes enclosing the statement list.
	path []ast.Node
}

func (s *selection) contains(pos token.Pos) bool { return s.from <= pos && pos < s.to }

// selectedStatements returns the statements the selection covers exactly. A
// selection running on over the closing brackets of what surrounds its
// statements covers the same ones.
func (c *actionContext) selectedStatements() (*selection, bool) {
	start, end := c.trimmedSelection()
	if start == end {
		return nil, false
	}
	sel, ok := c.coveredStatements(c.path, start, end)
	if !ok {
		cut := c.beforeUnopened(start, end)
		if cut == end || cut <= start {
			return nil, false
		}
		end = cut
		if sel, ok = c.coveredStatements(enclosingPath(c.file, start, end), start, end); !ok {
			return nil, false
		}
	}
	first, last := sel.stmts[0], sel.stmts[len(sel.stmts)-1]
	if !c.onlyComments(start, first.Pos()) {
		sel.from = first.Pos()
	}
	if last.End() < end && !c.onlyComments(last.End(), end) {
		sel.to = last.End()
	}
	sel.findFunction()
	return sel, sel.decl != nil
}

// coveredStatements returns the statements of the innermost list of path that
// lie in [start, end).
func (c *actionContext) coveredStatements(path []ast.Node, start, end token.Pos) (*selection, bool) {
	list, at := statementList(path, start, end)
	if at < 0 {
		return nil, false
	}
	sel := &selection{from: start, to: end, path: path[at:]}
	covered := sel.cover(list)
	return sel, covered
}

// beforeUnopened returns where the first bracket of [start, end) closing one
// opened before start is, if only such brackets and comments follow it, the
// space before it left out, and end otherwise.
func (c *actionContext) beforeUnopened(start, end token.Pos) token.Pos {
	text := []byte(c.slice(start, end))
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", fset.Base(), len(text)), text, nil, 0)
	depth, cut := 0, -1
	for {
		pos, tok, _ := s.Scan()
		switch tok {
		case token.EOF:
			if cut < 0 {
				return end
			}
			return start + token.Pos(len(bytes.TrimRight(text[:cut], " \t\r\n")))
		case token.LPAREN, token.LBRACK, token.LBRACE:
			depth++
		case token.RPAREN, token.RBRACK, token.RBRACE:
			if depth > 0 {
				depth--
			} else if cut < 0 {
				cut = fset.Position(pos).Offset
			}
			continue
		case token.SEMICOLON:
			continue
		}
		if cut >= 0 {
			return end
		}
	}
}

// cover records the statements of list inside the selection; it fails if
// there are none, or one straddles the selection.
func (s *selection) cover(list []ast.Stmt) bool {
	// A selection around the whole block may cut into its statements' lines.
	block, ok := s.path[0].(*ast.BlockStmt)
	whole := ok && block.Pos() >= s.from && block.End() <= s.to
	for _, stmt := range list {
		switch {
		case stmt.Pos() >= s.from && stmt.End() <= s.to:
			s.stmts = append(s.stmts, stmt)
		case stmt.Pos() < s.to && stmt.End() > s.from && !whole:
			return false
		}
	}
	return len(s.stmts) > 0
}

// statementList returns the innermost statement list with a statement inside
// [start, end), and the index in path of the node holding it, or -1.
func statementList(path []ast.Node, start, end token.Pos) ([]ast.Stmt, int) {
	covered := func(s ast.Stmt) bool { return s.Pos() >= start && s.End() <= end }
	for i, n := range path {
		var list []ast.Stmt
		switch n := n.(type) {
		case *ast.BlockStmt:
			list = n.List
		case *ast.CaseClause:
			list = n.Body
		case *ast.CommClause:
			list = n.Body
		}
		// A selected block stands for its statements; a list of clauses
		// is not a list of statements.
		if len(list) > 0 && !isClause(list[0]) && slices.ContainsFunc(list, covered) {
			return list, i
		}
	}
	return nil, -1
}

// findFunction records the declaration and the innermost function type around
// the selection.
func (s *selection) findFunction() {
	for _, n := range s.path {
		switch n := n.(type) {
		case *ast.FuncLit:
			if s.funcType == nil {
				s.funcType = n.Type
			}
		case *ast.FuncDecl:
			s.decl = n
			if s.funcType == nil {
				s.funcType = n.Type
			}
		}
	}
}

func isClause(s ast.Stmt) bool {
	switch s.(type) {
	case *ast.CaseClause, *ast.CommClause:
		return true
	}
	return false
}

// onlyComments reports whether [from, to) holds nothing but white space and
// comments, or an opening brace of a selected block.
func (c *actionContext) onlyComments(from, to token.Pos) bool {
	if from >= to {
		return true
	}
	rest := strings.TrimSpace(c.slice(from, to))
	for rest != "" {
		switch {
		case strings.HasPrefix(rest, "//"):
			_, after, _ := strings.Cut(rest, "\n")
			rest = after
		case strings.HasPrefix(rest, "/*"):
			_, after, ok := strings.Cut(rest, "*/")
			if !ok {
				return false
			}
			rest = after
		default:
			return false
		}
		rest = strings.TrimSpace(rest)
	}
	return true
}

// extractFunction offers to move the selected statements into a new function
// or method.
func (c *actionContext) extractFunction() {
	sel, ok := c.selectedStatements()
	if !ok {
		return
	}
	if plan, err := c.planExtract(sel, false); err == nil {
		c.add(KindExtractFunction, "Extract function", func(context.Context) ([]FileChange, error) {
			return c.applyExtract(plan)
		})
	}
	if sel.decl.Recv == nil {
		return
	}
	if plan, err := c.planExtract(sel, true); err == nil {
		c.add(KindExtractMethod, "Extract method", func(context.Context) ([]FileChange, error) {
			return c.applyExtract(plan)
		})
	}
}

// extractPlan is what the new function takes and returns.
type extractPlan struct {
	sel    *selection
	method bool
	recv   *types.Var
	params []*types.Var
	// outs are the variables the new function hands back, and declared
	// those of them the call site must declare.
	outs     []*types.Var
	declared map[*types.Var]bool
	// returns are the selection's own return statements. terminates means
	// every path through the selection reaches one.
	returns    []*ast.ReturnStmt
	terminates bool
	results    []types.Type
	typeParams []*types.TypeParam
}

// varUse summarizes how a function body uses one variable.
type varUse struct {
	// in and out record mentions inside and outside the selection.
	in, out, after bool
	// writtenIn and writtenOut record assignments; aliasedIn and
	// aliasedOut that the variable's address was taken.
	writtenIn, writtenOut bool
	aliasedIn, aliasedOut bool
	// capturedIn and capturedOut record use by a function literal inside,
	// respectively outside, the selection.
	capturedIn, capturedOut bool
}

func (c *actionContext) planExtract(sel *selection, method bool) (*extractPlan, error) {
	if err := c.checkControlFlow(sel); err != nil {
		return nil, err
	}
	plan := &extractPlan{sel: sel, method: method, declared: map[*types.Var]bool{}}
	if sel.decl.Recv != nil && len(sel.decl.Recv.List) == 1 && len(sel.decl.Recv.List[0].Names) == 1 {
		plan.recv, _ = c.info.Defs[sel.decl.Recv.List[0].Names[0]].(*types.Var)
	}
	// A receiver without a name leaves nothing to call the method on.
	if method && plan.recv == nil {
		return nil, unsafef("not inside a method with a named receiver")
	}

	order, uses, err := c.variableUses(sel)
	if err != nil {
		return nil, err
	}
	if err := c.planReturns(plan); err != nil {
		return nil, err
	}
	body := bodyFacts{
		inLoop:  slices.ContainsFunc(sel.path, isLoop),
		effects: c.hasCalls(sel.stmts),
		named:   c.namedResults(sel.funcType),
	}
	for _, v := range order {
		if err := c.planVariable(plan, v, uses[v], body); err != nil {
			return nil, err
		}
	}
	if err := c.planTypeParams(plan); err != nil {
		return nil, err
	}
	if err := c.checkLocalNames(plan); err != nil {
		return nil, err
	}
	// Every type must be nameable, or applying would fail.
	if _, err := plan.signature(c.imports()); err != nil {
		return nil, err
	}
	return plan, nil
}

// checkLocalNames fails if the new function would have to name a type or
// constant that only the surrounding function can.
func (c *actionContext) checkLocalNames(plan *extractPlan) error {
	var err error
	for _, stmt := range plan.sel.stmts {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				obj := c.info.Uses[id]
				if isLocalName(obj) && !plan.sel.contains(obj.Pos()) {
					err = unsafef("%s is declared inside the function", id.Name)
				}
			}
			return err == nil
		})
	}
	for _, v := range slices.Concat(plan.params, plan.outs) {
		if mentionsLocalType(v.Type(), 0) {
			return unsafef("the type of %s is declared inside the function", v.Name())
		}
	}
	return err
}

// isLocalName reports whether obj is a constant or a type, other than a type
// parameter, declared inside a function.
func isLocalName(obj types.Object) bool {
	switch obj := obj.(type) {
	case *types.Const:
		return isLocal(obj)
	case *types.TypeName:
		_, param := obj.Type().(*types.TypeParam)
		return !param && isLocal(obj)
	}
	return false
}

// mentionsLocalType reports whether writing t takes a type declared inside a
// function.
func mentionsLocalType(t types.Type, depth int) bool {
	switch t := t.(type) {
	case *types.Named:
		if isLocalName(t.Obj()) {
			return true
		}
	case *types.Alias:
		if isLocalName(t.Obj()) {
			return true
		}
	}
	found := false
	forEachComponent(t, depth, func(u types.Type, d int) { found = found || mentionsLocalType(u, d) })
	return found
}

// bodyFacts is what matters about the function surrounding a selection when
// deciding how a variable crosses into the new one.
type bodyFacts struct {
	// inLoop means the selection runs again, effects that it calls or
	// dereferences something.
	inLoop, effects bool
	named           map[*types.Var]bool
}

// planVariable records whether v, used as u, is a parameter or a result of
// the new function, failing if passing it would change behaviour.
func (c *actionContext) planVariable(plan *extractPlan, v *types.Var, u *varUse, body bodyFacts) error {
	if plan.sel.contains(v.Pos()) {
		plan.declare(v, u)
		return nil
	}
	if !u.in {
		return nil
	}
	observed := u.out && (u.after || body.inLoop || u.capturedOut) || body.named[v]
	if err := checkShared(v, u, observed, body); err != nil {
		return err
	}
	if v == plan.recv && plan.method {
		if u.writtenIn {
			return unsafef("the selection modifies the receiver")
		}
		return nil
	}
	plan.params = append(plan.params, v)
	if u.writtenIn && observed {
		return c.planResult(plan, v, body)
	}
	return nil
}

// planResult hands back v, which the selection changes and the caller goes
// on to read.
func (c *actionContext) planResult(plan *extractPlan, v *types.Var, body bodyFacts) error {
	if !plan.terminates {
		plan.outs = append(plan.outs, v)
		return nil
	}
	if body.named[v] || c.hasDefer(plan.sel.decl) {
		return unsafef("%s is observed after the function returns", v.Name())
	}
	return nil
}

// declare hands v, which the selection declares, back to the caller if it
// is used afterwards.
func (plan *extractPlan) declare(v *types.Var, u *varUse) {
	if u.after && !plan.terminates {
		plan.outs = append(plan.outs, v)
		plan.declared[v] = true
	}
}

// checkShared fails if v is reachable other than by name in a way a copy of
// it would not preserve.
func checkShared(v *types.Var, u *varUse, observed bool, body bodyFacts) error {
	switch {
	case u.aliasedIn && (u.out || body.inLoop):
		return unsafef("the selection takes the address of %s, which a copy would not preserve", v.Name())
	case (u.aliasedOut || u.capturedOut && u.writtenOut) && body.effects:
		return unsafef("%s may change through a reference while the selection runs", v.Name())
	case u.capturedIn && (u.writtenOut || u.writtenIn && observed):
		return unsafef("a function literal in the selection shares %s", v.Name())
	}
	return nil
}

// checkControlFlow rejects statements whose meaning depends on the function
// they are in.
func (c *actionContext) checkControlFlow(sel *selection) error {
	var err error
	for _, stmt := range sel.stmts {
		var stack []ast.Node
		ast.Inspect(stmt, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			if e := c.checkControl(sel, n, stack); e != nil {
				err = e
			}
			return true
		})
	}
	return err
}

// checkControl checks one node of the selection, stack leading to it from
// the selected statement.
func (c *actionContext) checkControl(sel *selection, n ast.Node, stack []ast.Node) error {
	switch n := n.(type) {
	case *ast.DeferStmt:
		if !slices.ContainsFunc(stack, func(n ast.Node) bool { _, lit := n.(*ast.FuncLit); return lit }) {
			return unsafef("a deferred call would run when the new function returns")
		}
	case *ast.CallExpr:
		if id, ok := n.Fun.(*ast.Ident); ok && id.Name == builtinRecover && c.info.Types[id].IsBuiltin() {
			return unsafef("recover depends on the calling function")
		}
	case *ast.BranchStmt:
		if c.leaves(sel, n, stack) {
			return unsafef("%s leaves the selection", n.Tok)
		}
	case *ast.LabeledStmt:
		if c.usedOutside(sel, c.info.Defs[n.Label]) {
			return unsafef("label %s is used outside the selection", n.Label.Name)
		}
	}
	return nil
}

// leaves reports whether br transfers control out of the selection.
func (c *actionContext) leaves(sel *selection, br *ast.BranchStmt, stack []ast.Node) bool {
	if br.Label != nil {
		label := c.info.Uses[br.Label]
		return label == nil || !sel.contains(label.Pos())
	}
	switch br.Tok {
	case token.BREAK:
		return !slices.ContainsFunc(stack, isBreakable)
	case token.CONTINUE:
		return !slices.ContainsFunc(stack, isLoop)
	case token.FALLTHROUGH:
		return !slices.ContainsFunc(stack, isSwitch)
	}
	return false
}

// usedOutside reports whether a branch outside the selection names label.
func (c *actionContext) usedOutside(sel *selection, label types.Object) bool {
	found := false
	ast.Inspect(sel.decl, func(n ast.Node) bool {
		br, ok := n.(*ast.BranchStmt)
		found = found || ok && br.Label != nil && c.info.Uses[br.Label] == label && !sel.contains(br.Pos())
		return !found
	})
	return found
}

func isSwitch(n ast.Node) bool {
	_, ok := n.(*ast.SwitchStmt)
	return ok
}

// rootVar returns the variable whose own storage e denotes a part of, or nil
// if e is reached through a pointer, slice or map.
func rootVar(info *types.Info, e ast.Expr) *types.Var {
	switch e := e.(type) {
	case *ast.Ident:
		v, _ := info.ObjectOf(e).(*types.Var)
		return v
	case *ast.ParenExpr:
		return rootVar(info, e.X)
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[e]; ok && !sel.Indirect() && !isPointer(info.TypeOf(e.X)) {
			return rootVar(info, e.X)
		}
	case *ast.IndexExpr:
		if _, ok := underlyingAs[*types.Array](info.TypeOf(e.X)); ok {
			return rootVar(info, e.X)
		}
	}
	return nil
}

// mutations calls written and aliased with each variable body assigns to or
// takes the address of.
func mutations(info *types.Info, body ast.Node, written, aliased func(*types.Var, token.Pos)) {
	report := func(f func(*types.Var, token.Pos), e ast.Expr) {
		if e == nil {
			return
		}
		if v := rootVar(info, e); v != nil {
			f(v, e.Pos())
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		for _, e := range assignedBy(info, n) {
			report(written, e)
		}
		report(aliased, addressedBy(info, n))
		return true
	})
}

// assignedBy returns the existing storage n assigns to.
func assignedBy(info *types.Info, n ast.Node) []ast.Expr {
	switch n := n.(type) {
	case *ast.AssignStmt:
		return slices.DeleteFunc(slices.Clone(n.Lhs), func(lhs ast.Expr) bool {
			id, ok := lhs.(*ast.Ident)
			return ok && info.Defs[id] != nil
		})
	case *ast.IncDecStmt:
		return []ast.Expr{n.X}
	case *ast.RangeStmt:
		if n.Tok == token.ASSIGN {
			return []ast.Expr{n.Key, n.Value}
		}
	}
	return nil
}

// addressedBy returns the operand whose address n takes, explicitly or by
// slicing an array or calling a pointer method, or nil.
func addressedBy(info *types.Info, n ast.Node) ast.Expr {
	switch n := n.(type) {
	case *ast.UnaryExpr:
		if n.Op == token.AND {
			return n.X
		}
	case *ast.SliceExpr:
		if _, ok := underlyingAs[*types.Array](info.TypeOf(n.X)); ok {
			return n.X
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[n]; ok && sel.Kind() == types.MethodVal && pointerReceiver(sel.Obj()) && !isPointer(info.TypeOf(n.X)) {
			return n.X
		}
	}
	return nil
}

// useCollector gathers how a function uses its variables, relative to a
// selection within it.
type useCollector struct {
	c    *actionContext
	sel  *selection
	uses map[*types.Var]*varUse
	// order holds the variables mentioned in the selection.
	order []*types.Var
	// stack leads to the node being visited.
	stack []ast.Node
	err   error
}

func (u *useCollector) use(v *types.Var) *varUse {
	use := u.uses[v]
	if use == nil {
		use = &varUse{}
		u.uses[v] = use
	}
	return use
}

func (u *useCollector) visit(n ast.Node) bool {
	if n == nil {
		u.stack = u.stack[:len(u.stack)-1]
		return true
	}
	u.stack = append(u.stack, n)
	id, ok := n.(*ast.Ident)
	if !ok {
		return true
	}
	switch obj := u.c.info.ObjectOf(id).(type) {
	case *types.Const, *types.TypeName:
		u.local(id, obj)
	case *types.Var:
		if !obj.IsField() && isLocal(obj) {
			u.variable(id, obj)
		}
	}
	return true
}

// local rejects a local constant or type used on the other side of the
// selection from its declaration.
func (u *useCollector) local(id *ast.Ident, obj types.Object) {
	if _, param := obj.Type().(*types.TypeParam); param || !isLocal(obj) {
		return
	}
	if u.sel.contains(id.Pos()) != u.sel.contains(obj.Pos()) {
		u.err = unsafef("%s is declared locally on the other side of the selection", obj.Name())
	}
}

func (u *useCollector) variable(id *ast.Ident, v *types.Var) {
	use := u.use(v)
	// The function literals around this mention that v comes from outside.
	var captors []*ast.FuncLit
	for _, n := range u.stack {
		if lit, ok := n.(*ast.FuncLit); ok && (v.Pos() < lit.Pos() || v.Pos() >= lit.End()) {
			captors = append(captors, lit)
		}
	}
	if u.sel.contains(id.Pos()) {
		use.capturedIn = use.capturedIn || slices.ContainsFunc(captors, func(l *ast.FuncLit) bool { return u.sel.contains(l.Pos()) })
		if !use.in {
			use.in = true
			u.order = append(u.order, v)
		}
		return
	}
	if u.c.info.Defs[id] == nil {
		use.out = true
		use.after = use.after || id.Pos() >= u.sel.to
		use.capturedOut = use.capturedOut || len(captors) > 0
	}
}

// mutated records the assignments to and addresses taken of the variables.
func (u *useCollector) mutated() {
	note := func(set func(*varUse, bool)) func(*types.Var, token.Pos) {
		return func(v *types.Var, at token.Pos) {
			if isLocal(v) {
				set(u.use(v), u.sel.contains(at))
			}
		}
	}
	mutations(u.c.info, u.sel.decl, note(func(use *varUse, inside bool) {
		use.writtenIn = use.writtenIn || inside
		use.writtenOut = use.writtenOut || !inside
	}), note(func(use *varUse, inside bool) {
		use.aliasedIn = use.aliasedIn || inside
		use.aliasedOut = use.aliasedOut || !inside
	}))
}

// variableUses returns the local variables of the selection's function, in
// order of first mention within the selection, with how each is used.
func (c *actionContext) variableUses(sel *selection) ([]*types.Var, map[*types.Var]*varUse, error) {
	u := &useCollector{c: c, sel: sel, uses: map[*types.Var]*varUse{}}
	ast.Inspect(sel.decl, u.visit)
	u.mutated()

	// A variable cannot be both a parameter and a new declaration of the
	// body's outermost scope.
	params := map[string]bool{}
	for _, v := range u.order {
		if !sel.contains(v.Pos()) {
			params[v.Name()] = true
		}
	}
	for _, v := range u.order {
		if sel.contains(v.Pos()) && params[v.Name()] && c.declaredDirectlyBy(sel, v) {
			u.err = unsafef("%s is declared again in the selection", v.Name())
		}
	}
	return u.order, u.uses, u.err
}

// declaredDirectlyBy reports whether v is declared by one of the selected
// statements itself rather than by something nested in it.
func (c *actionContext) declaredDirectlyBy(sel *selection, v *types.Var) bool {
	for _, stmt := range sel.stmts {
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && c.info.Defs[id] == v {
					return true
				}
			}
		case *ast.DeclStmt:
			if s.Pos() <= v.Pos() && v.Pos() < s.End() {
				return true
			}
		}
	}
	return false
}

func (c *actionContext) hasCalls(stmts []ast.Stmt) bool {
	found := false
	for _, s := range stmts {
		ast.Inspect(s, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && !c.pureCall(call) {
				found = true
			}
			if star, ok := n.(*ast.StarExpr); ok && !c.info.Types[star].IsType() {
				found = true
			}
			return !found
		})
	}
	return found
}

func (c *actionContext) hasDefer(decl ast.Node) bool {
	found := false
	ast.Inspect(decl, func(n ast.Node) bool {
		_, ok := n.(*ast.DeferStmt)
		found = found || ok
		return !found
	})
	return found
}

// namedResults returns the named result variables of funcType.
func (c *actionContext) namedResults(funcType *ast.FuncType) map[*types.Var]bool {
	out := map[*types.Var]bool{}
	if funcType.Results == nil {
		return out
	}
	for _, field := range funcType.Results.List {
		for _, name := range field.Names {
			if v, ok := c.info.Defs[name].(*types.Var); ok {
				out[v] = true
			}
		}
	}
	return out
}

// planReturns records the selection's return statements and what the new
// function must return for them.
func (c *actionContext) planReturns(plan *extractPlan) error {
	for _, stmt := range plan.sel.stmts {
		ast.Inspect(stmt, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				plan.returns = append(plan.returns, n)
			}
			return true
		})
	}
	if len(plan.returns) == 0 {
		return nil
	}
	results, ok := c.funcResults(plan.sel.path)
	if !ok {
		return unsafef("unknown result types")
	}
	plan.results = results
	last := plan.sel.stmts[len(plan.sel.stmts)-1]
	plan.terminates = c.terminating(last)
	for _, r := range plan.returns {
		if len(r.Results) == 0 && len(results) > 0 {
			return unsafef("a bare return refers to the named results")
		}
		if !plan.terminates && len(r.Results) != len(results) {
			return unsafef("a return statement forwards a call's results")
		}
	}
	return nil
}

// terminating reports whether s is a terminating statement in the sense of
// the language specification.
func (c *actionContext) terminating(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BlockStmt:
		return len(s.List) > 0 && c.terminating(s.List[len(s.List)-1])
	case *ast.LabeledStmt:
		return c.terminating(s.Stmt)
	case *ast.ExprStmt:
		return c.isPanic(s.X)
	case *ast.IfStmt:
		return s.Else != nil && c.terminating(s.Body) && c.terminating(s.Else)
	case *ast.ForStmt:
		return s.Cond == nil && !hasBreak(s.Body)
	case *ast.SwitchStmt:
		return c.terminatingClauses(s.Body, true)
	case *ast.TypeSwitchStmt:
		return c.terminatingClauses(s.Body, true)
	case *ast.SelectStmt:
		return c.terminatingClauses(s.Body, false)
	}
	return false
}

// isPanic reports whether e calls the built-in panic.
func (c *actionContext) isPanic(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == "panic" && c.info.Types[id].IsBuiltin()
}

func (c *actionContext) terminatingClauses(body *ast.BlockStmt, needDefault bool) bool {
	if hasBreak(body) || needDefault && !hasDefault(body) {
		return false
	}
	for _, s := range body.List {
		var list []ast.Stmt
		switch clause := s.(type) {
		case *ast.CaseClause:
			list = clause.Body
		case *ast.CommClause:
			list = clause.Body
		}
		if len(list) == 0 {
			return false
		}
		last := list[len(list)-1]
		if br, ok := last.(*ast.BranchStmt); ok && br.Tok == token.FALLTHROUGH {
			continue
		}
		if !c.terminating(last) {
			return false
		}
	}
	return true
}

// hasBreak reports whether body may be left by a break. It errs towards
// true for breaks nested in inner statements carrying labels.
func hasBreak(body *ast.BlockStmt) bool {
	found := false
	var walk func(n ast.Node, nested bool)
	walk = func(root ast.Node, nested bool) {
		ast.Inspect(root, func(n ast.Node) bool {
			if n != root && n != nil && isBreakable(n) {
				walk(n, true)
				return false
			}
			if br, ok := n.(*ast.BranchStmt); ok && br.Tok == token.BREAK && (br.Label != nil || !nested) {
				found = true
			}
			return true
		})
	}
	walk(body, false)
	return found
}

// planTypeParams collects the type parameters the new function must declare.
func (c *actionContext) planTypeParams(plan *extractPlan) error {
	seen := map[*types.TypeParam]bool{}
	var finder func(t types.Type, depth int)
	finder = func(t types.Type, depth int) {
		if tp, ok := t.(*types.TypeParam); ok {
			if !seen[tp] {
				seen[tp] = true
				plan.typeParams = append(plan.typeParams, tp)
			}
			return
		}
		forEachComponent(t, depth, finder)
	}
	for _, v := range slices.Concat(plan.params, plan.outs) {
		finder(v.Type(), 0)
	}
	for _, t := range plan.results {
		finder(t, 0)
	}
	for _, stmt := range plan.sel.stmts {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok {
				if t := c.info.TypeOf(e); t != nil {
					finder(t, 0)
				}
			}
			return true
		})
	}
	if len(plan.typeParams) > 0 && plan.sel.decl.Type.TypeParams == nil && !plan.method {
		return unsafef("the selection refers to the receiver's type parameters")
	}
	for _, tp := range plan.typeParams {
		if !plan.method && c.typeParamConstraint(plan.sel.decl, tp) == "" {
			return unsafef("cannot declare type parameter %s", tp.Obj().Name())
		}
	}
	return nil
}

// forEachComponent calls visit with each type t is composed of.
func forEachComponent(t types.Type, depth int, visit func(types.Type, int)) {
	if depth > 10 {
		return
	}
	depth++
	switch t := t.(type) {
	case *types.Pointer:
		visit(t.Elem(), depth)
	case *types.Slice:
		visit(t.Elem(), depth)
	case *types.Array:
		visit(t.Elem(), depth)
	case *types.Chan:
		visit(t.Elem(), depth)
	case *types.Map:
		visit(t.Key(), depth)
		visit(t.Elem(), depth)
	case *types.Signature:
		for v := range t.Params().Variables() {
			visit(v.Type(), depth)
		}
		for v := range t.Results().Variables() {
			visit(v.Type(), depth)
		}
	case *types.Struct:
		for v := range t.Fields() {
			visit(v.Type(), depth)
		}
	case *types.Named:
		for a := range t.TypeArgs().Types() {
			visit(a, depth)
		}
	}
}

// typeParamConstraint returns the source of the constraint decl declares for
// tp, or "" if decl does not declare it.
func (c *actionContext) typeParamConstraint(decl *ast.FuncDecl, tp *types.TypeParam) string {
	if decl.Type.TypeParams == nil {
		return ""
	}
	for _, field := range decl.Type.TypeParams.List {
		for _, name := range field.Names {
			if c.info.Defs[name] == tp.Obj() {
				return c.src(field.Type)
			}
		}
	}
	return ""
}

func (c *actionContext) applyExtract(plan *extractPlan) ([]FileChange, error) {
	sel := plan.sel
	imports := c.imports()

	base := "newFunction"
	if plan.method {
		base = "newMethod"
	}
	name := c.freshName(base, sel.from, nil)

	sig, err := plan.signature(imports)
	if err != nil {
		return nil, err
	}
	flag := len(plan.returns) > 0 && !plan.terminates
	body, tail, err := c.extractedBody(plan, imports, flag)
	if err != nil {
		return nil, err
	}

	var decl strings.Builder
	decl.WriteString("\n\nfunc ")
	callee := name
	if plan.method {
		decl.WriteString(c.slice(sel.decl.Recv.Pos(), sel.decl.Recv.End()) + " " + name)
		callee = plan.recv.Name() + "." + name
	} else {
		declared, typeArgs := c.typeParamLists(plan)
		decl.WriteString(name + declared)
		callee += typeArgs
	}
	decl.WriteString(sig + " {\n" + body + tail + "}")

	args := make([]string, len(plan.params))
	for i, v := range plan.params {
		args[i] = v.Name()
	}
	replacement, err := c.callSite(plan, imports, callee+"("+strings.Join(args, ", ")+")", flag)
	if err != nil {
		return nil, err
	}
	edits := []Edit{
		c.edit(sel.from, sel.to, replacement),
		c.edit(sel.decl.End(), sel.decl.End(), decl.String()),
	}
	return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
}

// signature spells the parameters and results of the new function.
func (plan *extractPlan) signature(imports *importSet) (string, error) {
	var params, results []string
	for _, v := range plan.params {
		t, err := imports.typeString(v.Type())
		if err != nil {
			return "", err
		}
		params = append(params, v.Name()+" "+t)
	}
	returned := slices.Clone(plan.results)
	for _, v := range plan.outs {
		returned = append(returned, v.Type())
	}
	for _, t := range returned {
		s, err := imports.typeString(t)
		if err != nil {
			return "", err
		}
		results = append(results, s)
	}
	// A selection that may or may not return says which it did.
	if len(plan.returns) > 0 && !plan.terminates {
		results = append(results, "bool")
	}

	sig := "(" + strings.Join(params, ", ") + ")"
	switch len(results) {
	case 0:
		return sig, nil
	case 1:
		return sig + " " + results[0], nil
	}
	return sig + " (" + strings.Join(results, ", ") + ")", nil
}

// typeParamLists returns the type parameter list the new function declares,
// and the type arguments its call needs when they cannot be inferred from
// the arguments.
func (c *actionContext) typeParamLists(plan *extractPlan) (declared, args string) {
	if len(plan.typeParams) == 0 {
		return "", ""
	}
	var params, names []string
	inferred := true
	for _, tp := range plan.typeParams {
		params = append(params, tp.Obj().Name()+" "+c.typeParamConstraint(plan.sel.decl, tp))
		names = append(names, tp.Obj().Name())
		inferred = inferred && slices.ContainsFunc(plan.params, func(v *types.Var) bool { return v.Type() == types.Type(tp) })
	}
	declared = "[" + strings.Join(params, ", ") + "]"
	if !inferred {
		args = "[" + strings.Join(names, ", ") + "]"
	}
	return declared, args
}

// extractedBody returns the new function's statements, reindented, and the
// return statement closing it.
func (c *actionContext) extractedBody(plan *extractPlan, imports *importSet, flag bool) (body, tail string, err error) {
	sel := plan.sel
	var zeroOuts, zeroResults []string
	for _, v := range plan.outs {
		z, err := imports.zeroValue(v.Type())
		if err != nil {
			return "", "", err
		}
		zeroOuts = append(zeroOuts, z)
	}
	for _, t := range plan.results {
		z, err := imports.zeroValue(t)
		if err != nil {
			return "", "", err
		}
		zeroResults = append(zeroResults, z)
	}
	var edits []Edit
	if flag {
		// Insert after what is there: reindenting applies edits line by line,
		// and a return may span several.
		extra := strings.Join(append(slices.Clone(zeroOuts), "true"), ", ")
		for _, r := range plan.returns {
			at, sep := r.Return+token.Pos(len("return")), " "
			if n := len(r.Results); n > 0 {
				at, sep = r.Results[n-1].End(), ", "
			}
			edits = append(edits, c.edit(at, at, sep+extra))
		}
	}
	text := c.reindent(sel.from, sel.to, "\t", edits)

	var values []string
	switch {
	case flag:
		values = append(values, zeroResults...)
		for _, v := range plan.outs {
			values = append(values, v.Name())
		}
		values = append(values, identFalse)
	case !plan.terminates:
		for _, v := range plan.outs {
			values = append(values, v.Name())
		}
	}
	if len(values) > 0 {
		tail = "\treturn " + strings.Join(values, ", ") + "\n"
	}
	return text + "\n", tail, nil
}

// reindent returns [from, to) of the queried file, with edits applied, moved
// to the indentation indent.
func (c *actionContext) reindent(from, to token.Pos, indent string, edits []Edit) string {
	return reindentRange(c.file, c.tf, c.text, from, to, indent, edits)
}

// reindentRange returns [from, to) of file, with edits applied, moved from the
// indentation of its first line to indent. Lines inside multi-line string
// literals are left alone.
func reindentRange(file *ast.File, tf *token.File, text []byte, from, to token.Pos, indent string, edits []Edit) string {
	old := indentAt(text, tf.Offset(from))
	verbatim := map[int]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			for line := tf.Line(lit.Pos()) + 1; line <= tf.Line(lit.End()); line++ {
				verbatim[line] = true
			}
		}
		return true
	})
	sorted := slices.Clone(edits)
	slices.SortFunc(sorted, func(a, b Edit) int { return b.Range.StartOffset - a.Range.StartOffset })
	var b strings.Builder
	offset := tf.Offset(from)
	line := tf.Line(from)
	for i, l := range strings.SplitAfter(string(text[offset:tf.Offset(to)]), "\n") {
		end := offset + len(l)
		content := l
		// Edits apply right to left so that earlier offsets stay valid.
		for _, e := range sorted {
			if e.Range.StartOffset >= offset && e.Range.EndOffset <= end {
				content = content[:e.Range.StartOffset-offset] + e.NewText + content[e.Range.EndOffset-offset:]
			}
		}
		switch {
		case verbatim[line+i]:
		case i == 0:
			content = indent + content
		case strings.TrimSpace(content) != "":
			content = indent + strings.TrimPrefix(content, old)
		}
		b.WriteString(content)
		offset = end
	}
	return b.String()
}

// callSite returns the statements replacing the selection with call, flag
// meaning the new function also reports whether the caller must return.
func (c *actionContext) callSite(plan *extractPlan, imports *importSet, call string, flag bool) (string, error) {
	indent := c.lineIndent(plan.sel.from)
	if plan.terminates {
		if len(plan.results) == 0 {
			return call + "\n" + indent + "return", nil
		}
		return "return " + call, nil
	}
	outs := make([]string, len(plan.outs))
	for i, v := range plan.outs {
		outs[i] = v.Name()
	}
	var returned []string
	should := ""
	lhs := outs
	if flag {
		returned, should = c.returnNames(plan, outs)
		lhs = append(append(slices.Clone(returned), outs...), should)
	}

	var lines []string
	declaredAll := len(plan.declared) == len(plan.outs)
	switch {
	case len(lhs) == 0:
		lines = append(lines, call)
	case flag && len(plan.outs) == 0, !flag && declaredAll && len(plan.outs) > 0:
		lines = append(lines, strings.Join(lhs, ", ")+" := "+call)
	case !flag && len(plan.declared) == 0:
		lines = append(lines, strings.Join(lhs, ", ")+" = "+call)
	default:
		// Mixing new and existing variables: declare the new ones first so
		// that ":=" cannot shadow the others.
		declarations, err := plan.declarations(imports, returned, should)
		if err != nil {
			return "", err
		}
		declarations = append(declarations, strings.Join(lhs, ", ")+" = "+call)
		lines = declarations
	}
	if flag {
		lines = append(lines, earlyReturn(should, returned)...)
	}
	return strings.Join(lines, "\n"+indent), nil
}

// earlyReturn is the statement returning values if should is set.
func earlyReturn(should string, values []string) []string {
	ret := "\treturn"
	if len(values) > 0 {
		ret += " " + strings.Join(values, ", ")
	}
	return []string{"if " + should + " {", ret, "}"}
}

// returnNames picks the variables receiving the values to return and the
// flag saying whether to.
func (c *actionContext) returnNames(plan *extractPlan, outs []string) (returned []string, should string) {
	taken := map[string]bool{}
	for _, out := range outs {
		taken[out] = true
	}
	for _, t := range plan.results {
		n := c.freshName(typeBasedName(t), plan.sel.from, taken)
		taken[n] = true
		returned = append(returned, n)
	}
	return returned, c.freshName("shouldReturn", plan.sel.from, taken)
}

// declarations declares, ahead of the call, the variables it assigns that do
// not exist yet.
func (plan *extractPlan) declarations(imports *importSet, returned []string, should string) ([]string, error) {
	var lines []string
	declare := func(name string, t types.Type) error {
		spelled, err := imports.typeString(t)
		lines = append(lines, "var "+name+" "+spelled)
		return err
	}
	for _, v := range plan.outs {
		if plan.declared[v] {
			if err := declare(v.Name(), v.Type()); err != nil {
				return nil, err
			}
		}
	}
	for i, name := range returned {
		if err := declare(name, plan.results[i]); err != nil {
			return nil, err
		}
	}
	if should != "" {
		lines = append(lines, "var "+should+" bool")
	}
	return lines, nil
}
