package langfeat

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/types/typeutil"
)

// diagnosticSite is one diagnostic a quickfix may resolve, with the syntax
// it points at.
type diagnosticSite struct {
	index int
	msg   string
	path  []ast.Node
}

// quickFixes offers the fixes for the type errors among the query's
// diagnostics.
func (c *actionContext) quickFixes() {
	for i, d := range c.q.Diagnostics {
		start, err := posForOffset(c.tf, d.Start)
		if err != nil {
			continue
		}
		path, _ := astutil.PathEnclosingInterval(c.file, start, start)
		site := diagnosticSite{index: i, msg: d.Message, path: path}
		switch msg := d.Message; {
		case strings.HasPrefix(msg, "undefined: "):
			c.createUndeclared(site)
		case strings.HasPrefix(msg, "not enough return values"), strings.HasPrefix(msg, "too many return values"):
			c.fillReturns(site)
		case strings.HasPrefix(msg, "no new variables on left side of :="):
			c.noNewVars(site)
		case strings.HasPrefix(msg, "assignment mismatch:"):
			c.assignmentMismatch(site)
		case strings.HasPrefix(msg, "declared and not used: "), strings.HasSuffix(msg, " declared and not used"):
			c.removeVariable(site)
		case strings.Contains(msg, "has no field or method"):
			c.declareCalledMethod(site)
		case strings.Contains(msg, "missing method"), strings.Contains(msg, "not implement"):
			c.stubInterface(site)
		}
	}
}

func (c *actionContext) fix(site diagnosticSite, title string, apply func(context.Context) ([]FileChange, error)) {
	c.addFix(KindQuickFix, title, site.index, apply)
}

// fixNow offers the action made of edits to the queried file.
func (c *actionContext) fixNow(site diagnosticSite, title string, edits ...Edit) {
	c.fix(site, title, func(context.Context) ([]FileChange, error) { return c.change(edits...) })
}

// noNewVars turns a ":=" that declares nothing into "=".
func (c *actionContext) noNewVars(site diagnosticSite) {
	assign, _ := enclosing[*ast.AssignStmt](site.path)
	if assign == nil || assign.Tok != token.DEFINE {
		return
	}
	for _, lhs := range assign.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok {
			return
		}
		if id.Name == "_" {
			continue
		}
		if _, ok := c.info.Uses[id].(*types.Var); !ok {
			return
		}
	}
	c.fixNow(site, "Change ':=' to '='", c.edit(assign.TokPos, assign.TokPos+token.Pos(len(":=")), "="))
}

// assignmentMismatch reconciles the number of variables with the number of
// values a call returns by adding or removing blanks.
func (c *actionContext) assignmentMismatch(site diagnosticSite) {
	lhs, rhs := assignmentSides(site.path)
	if len(rhs) != 1 || len(lhs) == 0 {
		return
	}
	call, ok := ast.Unparen(rhs[0]).(*ast.CallExpr)
	if !ok {
		return
	}
	want := 1
	if tuple, ok := c.info.TypeOf(call).(*types.Tuple); ok {
		want = tuple.Len()
	}
	switch {
	case want > len(lhs):
		end := lhs[len(lhs)-1].End()
		c.fixNow(site, "Add missing blank variables", c.edit(end, end, strings.Repeat(", _", want-len(lhs))))
	case want >= 1 && want < len(lhs):
		for _, extra := range lhs[want:] {
			if id, ok := extra.(*ast.Ident); !ok || id.Name != "_" {
				return
			}
		}
		c.fixNow(site, "Remove extra blank variables", c.edit(lhs[want-1].End(), lhs[len(lhs)-1].End(), ""))
	}
}

// assignmentSides returns the variables and values of the innermost
// assignment or untyped variable declaration on path.
func assignmentSides(path []ast.Node) (lhs, rhs []ast.Expr) {
	for _, n := range path {
		switch n := n.(type) {
		case *ast.AssignStmt:
			return n.Lhs, n.Rhs
		case *ast.ValueSpec:
			if n.Type != nil {
				return nil, nil
			}
			for _, name := range n.Names {
				lhs = append(lhs, name)
			}
			return lhs, n.Values
		}
	}
	return nil, nil
}

// fillReturns completes a return statement whose values do not match the
// function's results.
func (c *actionContext) fillReturns(site diagnosticSite) {
	ret, at := enclosing[*ast.ReturnStmt](site.path)
	if ret == nil {
		return
	}
	results, ok := c.funcResults(site.path[at:])
	if !ok {
		return
	}
	for _, r := range ret.Results {
		t := c.info.TypeOf(r)
		if _, tuple := t.(*types.Tuple); tuple || t == nil {
			return
		}
	}
	if len(results) == 0 {
		c.deleteReturnValues(site, ret)
		return
	}
	c.fix(site, "Fill in return values", func(context.Context) ([]FileChange, error) {
		imports := c.imports()
		remaining := slices.Clone(ret.Results)
		values := make([]string, len(results))
		for i, want := range results {
			if match := c.matchingValue(remaining, want); match >= 0 {
				values[i] = c.src(remaining[match])
				remaining = slices.Delete(remaining, match, match+1)
				continue
			}
			value, err := c.missingValue(imports, want, ret.Pos())
			if err != nil {
				return nil, err
			}
			values[i] = value
		}
		if slices.ContainsFunc(remaining, func(e ast.Expr) bool { return !isZeroLiteral(e) }) {
			return nil, unsafef("return statement has values matching no result")
		}
		edits := []Edit{c.edit(ret.Pos(), ret.End(), "return "+strings.Join(values, ", "))}
		return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
	})
}

// matchingValue returns the index of the value to return as a result of type
// want, preferring one that is not a mere zero, or -1.
func (c *actionContext) matchingValue(values []ast.Expr, want types.Type) int {
	match := -1
	for i, have := range values {
		if !types.AssignableTo(c.info.TypeOf(have), want) {
			continue
		}
		match = i
		if !isZeroLiteral(have) {
			break
		}
	}
	return match
}

// missingValue spells a result of type want that the return statement at pos
// does not provide: the err in scope for an error, else the zero value.
func (c *actionContext) missingValue(imports *importSet, want types.Type, pos token.Pos) (string, error) {
	if v, ok := c.lookup("err", pos).(*types.Var); ok && isErrorType(want) && types.AssignableTo(v.Type(), want) {
		return v.Name(), nil
	}
	return imports.zeroValue(want)
}

func isErrorType(t types.Type) bool { return types.Identical(t, types.Universe.Lookup("error").Type()) }

// isZeroLiteral reports whether e is an obvious zero value.
func isZeroLiteral(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.BasicLit:
		return e.Value == "0" || e.Value == `""`
	case *ast.Ident:
		return e.Name == identNil || e.Name == identFalse
	}
	return false
}

// deleteReturnValues removes the values returned by a function that has no
// results, keeping the calls among them.
func (c *actionContext) deleteReturnValues(site diagnosticSite, ret *ast.ReturnStmt) {
	var calls []string
	for _, r := range ret.Results {
		if call, ok := ast.Unparen(r).(*ast.CallExpr); ok && c.isStatementCall(call) {
			calls = append(calls, c.src(call))
		} else if !c.sideEffectFree(r) {
			return
		}
	}
	calls = append(calls, "return")
	if len(calls) > 1 {
		if _, ok := c.parentOf(ret).(*ast.BlockStmt); !ok {
			if _, ok := c.parentOf(ret).(*ast.CaseClause); !ok {
				return
			}
		}
	}
	// A variable only these values used would become unused.
	for _, r := range ret.Results {
		if _, ok := ast.Unparen(r).(*ast.CallExpr); !ok && c.lastUseOfLocal(r) {
			return
		}
	}
	c.fixNow(site, "Delete return values", c.edit(ret.Pos(), ret.End(), strings.Join(calls, "\n"+c.lineIndent(ret.Pos()))))
}

// isStatementCall reports whether call may stand alone as a statement.
func (c *actionContext) isStatementCall(call *ast.CallExpr) bool {
	if tv, ok := c.info.Types[call.Fun]; ok && (tv.IsType() || tv.IsBuiltin()) {
		return false
	}
	return true
}

// parentOf returns the node directly enclosing n.
func (c *actionContext) parentOf(n ast.Node) ast.Node {
	path, _ := astutil.PathEnclosingInterval(c.file, n.Pos(), n.End())
	for i, p := range path {
		if p == n && i+1 < len(path) {
			return path[i+1]
		}
	}
	return nil
}

// sideEffectFree reports whether evaluating e can neither have an effect nor
// panic.
func (c *actionContext) sideEffectFree(e ast.Expr) bool {
	return sideEffectFree(c.info, e)
}

func sideEffectFree(info *types.Info, e ast.Expr) bool {
	if tv, ok := info.Types[e]; ok && (tv.Value != nil || tv.IsType() || tv.IsNil()) {
		return true
	}
	switch e := e.(type) {
	case *ast.Ident, *ast.BasicLit, *ast.FuncLit:
		return true
	case *ast.ParenExpr:
		return sideEffectFree(info, e.X)
	case *ast.UnaryExpr:
		return e.Op != token.ARROW && sideEffectFree(info, e.X)
	case *ast.BinaryExpr:
		return operationFree(info, e)
	case *ast.SelectorExpr:
		// Selecting through a pointer can panic.
		sel, ok := info.Selections[e]
		return (!ok || !sel.Indirect()) && sideEffectFree(info, e.X)
	case *ast.CompositeLit:
		return elementsFree(info, e)
	}
	return false
}

// operationFree reports whether evaluating e has no effect; division and
// shifts can panic.
func operationFree(info *types.Info, e *ast.BinaryExpr) bool {
	switch e.Op {
	case token.QUO, token.REM, token.SHL, token.SHR:
		return false
	}
	return sideEffectFree(info, e.X) && sideEffectFree(info, e.Y)
}

// elementsFree reports whether no element of lit has an effect.
func elementsFree(info *types.Info, lit *ast.CompositeLit) bool {
	return !slices.ContainsFunc(lit.Elts, func(elt ast.Expr) bool {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			elt = kv.Value
		}
		return !sideEffectFree(info, elt)
	})
}

// lastUseOfLocal reports whether e mentions a local variable whose only use
// is within e, so that removing e would leave it unused.
func (c *actionContext) lastUseOfLocal(e ast.Node) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		v, ok := c.info.Uses[id].(*types.Var)
		if !ok || !isLocal(v) || v.IsField() || c.isParam(v) {
			return true
		}
		for use, obj := range c.info.Uses {
			if obj == v && (use.Pos() < e.Pos() || use.Pos() >= e.End()) {
				return true
			}
		}
		found = true
		return true
	})
	return found
}

// isLocal reports whether obj is declared inside a function.
func isLocal(obj types.Object) bool {
	p := obj.Parent()
	if p == nil {
		return false
	}
	return obj.Pkg() != nil && p != obj.Pkg().Scope() && p != types.Universe
}

// isParam reports whether v is a parameter, result or receiver, which Go
// does not require to be used.
func (c *actionContext) isParam(v *types.Var) bool {
	path, _ := astutil.PathEnclosingInterval(c.file, v.Pos(), v.Pos())
	for _, n := range path {
		switch n.(type) {
		case *ast.Field:
			return true
		case *ast.BlockStmt:
			return false
		}
	}
	return false
}

// removeVariable offers to delete the declaration of an unused variable
// outright, when its initializer can go with it.
func (c *actionContext) removeVariable(site diagnosticSite) {
	if len(site.path) < 2 {
		return
	}
	id, ok := site.path[0].(*ast.Ident)
	if !ok {
		return
	}
	if guard, ok := typeSwitchGuard(site.path); ok {
		c.fixNow(site, "Remove unused variable "+id.Name, c.edit(id.Pos(), guard.Rhs[0].Pos(), ""))
		return
	}
	v, ok := c.info.Defs[id].(*types.Var)
	if !ok {
		return
	}
	if c.writeCount(v) > 0 {
		c.blankVariable(site, id, v)
		return
	}
	stmt := c.soleDeclaration(site.path)
	if stmt == nil {
		return
	}
	switch c.parentOf(stmt).(type) {
	case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
	default:
		return
	}
	start := c.off(stmt.Pos()) - len(c.lineIndent(stmt.Pos()))
	end := c.off(stmt.End())
	if end < len(c.text) && c.text[end] == '\n' {
		end++
	}
	c.fixNow(site, "Remove variable "+id.Name, Edit{Range: Range{StartOffset: start, EndOffset: end}})
}

// soleDeclaration returns the statement declaring the variable path[0] and
// nothing else, if its initializer can be dropped with it.
func (c *actionContext) soleDeclaration(path []ast.Node) ast.Stmt {
	switch p := path[1].(type) {
	case *ast.AssignStmt:
		if p.Tok == token.DEFINE && len(p.Lhs) == 1 && len(p.Rhs) == 1 && c.removable(p.Rhs[0]) {
			return p
		}
	case *ast.ValueSpec:
		if len(path) < 4 || len(p.Names) != 1 || len(p.Values) == 1 && !c.removable(p.Values[0]) {
			return nil
		}
		if decl, ok := path[2].(*ast.GenDecl); ok && len(decl.Specs) == 1 {
			stmt, _ := path[3].(ast.Stmt)
			return stmt
		}
	}
	return nil
}

func (c *actionContext) removable(e ast.Expr) bool {
	return c.sideEffectFree(e) && !c.lastUseOfLocal(e)
}

// writeCount counts the statements assigning to v after its declaration.
func (c *actionContext) writeCount(v *types.Var) int {
	n := 0
	for _, obj := range c.info.Uses {
		if obj == v {
			n++
		}
	}
	return n
}

// createUndeclared offers to declare an undefined name used in a function
// body: a function if it is called, otherwise a variable.
func (c *actionContext) createUndeclared(site diagnosticSite) {
	if len(site.path) < 2 {
		return
	}
	id, ok := site.path[0].(*ast.Ident)
	if !ok || id.Name != strings.TrimPrefix(site.msg, "undefined: ") || id.Name == "_" {
		return
	}
	if block, _ := enclosing[*ast.BlockStmt](site.path); block == nil {
		return
	}
	switch p := site.path[1].(type) {
	case *ast.SelectorExpr:
		return
	case *ast.CompositeLit:
		if p.Type == id {
			return
		}
	case *ast.CallExpr:
		if p.Fun == id {
			c.createFunction(site, id, p)
			return
		}
	}
	c.createVariable(site, id)
}

func (c *actionContext) createVariable(site diagnosticSite, id *ast.Ident) {
	if assign, ok := site.path[1].(*ast.AssignStmt); ok && c.canDefine(assign, id) {
		c.fixNow(site, "Create variable "+id.Name, c.edit(assign.TokPos, assign.TokPos+1, ":="))
		return
	}

	// Declare it before the first statement, in the innermost block holding
	// every mention, that uses it.
	_, at := enclosing[*ast.FuncDecl](site.path)
	if at < 0 {
		return
	}
	decl := site.path[at]
	before, mentions := c.insertionPoint(decl, id.Name)
	if before == nil {
		return
	}

	var typ types.Type
	for _, m := range mentions {
		path, _ := astutil.PathEnclosingInterval(c.file, m.Pos(), m.End())
		if typ = c.expectedType(path); typ != nil {
			break
		}
	}
	if typ == nil {
		return
	}
	c.fix(site, "Create variable "+id.Name, func(context.Context) ([]FileChange, error) {
		imports := c.imports()
		line, err := variableLine(imports, id.Name, typ)
		if err != nil {
			return nil, err
		}
		edits := []Edit{c.edit(before.Pos(), before.Pos(), line+"\n"+c.lineIndent(before.Pos()))}
		return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
	})
}

// insertionPoint returns the undeclared mentions of name in decl, and the
// statement to declare it before: the first, in the innermost block holding
// every mention, that has one.
func (c *actionContext) insertionPoint(decl ast.Node, name string) (ast.Stmt, []*ast.Ident) {
	var mentions []*ast.Ident
	ast.Inspect(decl, func(n ast.Node) bool {
		if m, ok := n.(*ast.Ident); ok && m.Name == name && c.info.ObjectOf(m) == nil {
			mentions = append(mentions, m)
		}
		return true
	})
	if len(mentions) == 0 {
		return nil, nil
	}
	first, last := mentions[0], mentions[len(mentions)-1]
	var list []ast.Stmt
	ast.Inspect(decl, func(n ast.Node) bool {
		if n == nil || n.Pos() > first.Pos() || n.End() < last.End() {
			return false
		}
		switch n := n.(type) {
		case *ast.BlockStmt:
			list = n.List
		case *ast.CaseClause:
			list = n.Body
		case *ast.CommClause:
			list = n.Body
		}
		return true
	})
	i := slices.IndexFunc(list, func(s ast.Stmt) bool { return s.End() >= first.End() })
	if i < 0 {
		return nil, nil
	}
	return list[i], mentions
}

// variableLine spells the declaration of a variable of type typ: ":=" with
// its zero value where that yields the type, "var" otherwise.
func variableLine(imports *importSet, name string, typ types.Type) (string, error) {
	spelled, err := imports.typeString(typ)
	if err != nil {
		return "", err
	}
	basic, ok := typ.(*types.Basic)
	if !ok || !types.Identical(types.Default(untypedOf(basic)), basic) {
		return "var " + name + " " + spelled, nil
	}
	zero, err := imports.zeroValue(basic)
	if err != nil {
		return "", err
	}
	return name + " := " + zero, nil
}

// untypedOf returns the untyped constant type whose literals spell t's zero
// value.
func untypedOf(t *types.Basic) types.Type {
	switch {
	case t.Info()&types.IsBoolean != 0:
		return types.Typ[types.UntypedBool]
	case t.Info()&types.IsString != 0:
		return types.Typ[types.UntypedString]
	case t.Info()&types.IsInteger != 0:
		return types.Typ[types.UntypedInt]
	}
	return types.Typ[types.Invalid]
}

// canDefine reports whether assign, whose left side holds the undefined id,
// can declare it by turning "=" into ":=" without shadowing anything.
func (c *actionContext) canDefine(assign *ast.AssignStmt, id *ast.Ident) bool {
	if assign.Tok != token.ASSIGN || len(assign.Lhs) == 0 {
		return false
	}
	if _, ok := c.parentOf(assign).(*ast.LabeledStmt); ok {
		return false
	}
	onLeft := false
	scope := c.scopeAt(assign.Pos())
	for _, lhs := range assign.Lhs {
		other, ok := lhs.(*ast.Ident)
		if !ok {
			return false
		}
		if other == id {
			onLeft = true
			continue
		}
		if obj := c.info.Uses[other]; obj != nil && obj.Parent() != scope {
			return false
		}
	}
	if !onLeft {
		return false
	}
	for _, rhs := range assign.Rhs {
		if namesIn(rhs)[id.Name] || validType(c.info.TypeOf(rhs)) == nil {
			return false
		}
	}
	return true
}

// param is one parameter or result of a signature to be generated.
type genParam struct {
	name string
	typ  types.Type
}

// signatureFromCall infers the parameters and results a function must have
// for call, found at path, to type-check.
func (c *actionContext) signatureFromCall(call *ast.CallExpr, path []ast.Node) (params, results []genParam, ok bool) {
	params, ok = c.paramsFromCall(call)
	if !ok {
		return nil, nil, false
	}
	results, ok = c.resultsFromContext(call, path)
	return params, results, ok
}

// paramsFromCall names and types a parameter for each argument of call.
func (c *actionContext) paramsFromCall(call *ast.CallExpr) (params []genParam, ok bool) {
	taken := map[string]bool{"_": true}
	for i, arg := range call.Args {
		t := defaulted(validType(c.info.TypeOf(arg)))
		spread := call.Ellipsis.IsValid() && i == len(call.Args)-1
		if _, tuple := t.(*types.Tuple); tuple || t == nil || spread {
			return nil, false
		}
		name := paramNameFor(arg, t)
		base := name
		for n := 1; taken[name] || token.IsKeyword(name) || types.Universe.Lookup(name) != nil; n++ {
			name = fmt.Sprintf("%s%d", base, n)
		}
		taken[name] = true
		params = append(params, genParam{name: name, typ: t})
	}

	return params, true
}

// resultsFromContext infers the results of the function call, found at path,
// calls from the use made of them.
func (c *actionContext) resultsFromContext(call *ast.CallExpr, path []ast.Node) (results []genParam, ok bool) {
	typed := func(ts ...types.Type) []genParam {
		out := make([]genParam, len(ts))
		for i, t := range ts {
			if t == nil {
				t = types.Universe.Lookup("any").Type()
			}
			out[i] = genParam{typ: t}
		}
		return out
	}
	switch parent := path[0].(type) {
	case *ast.ExprStmt, *ast.GoStmt, *ast.DeferStmt:
		return nil, true
	case *ast.AssignStmt:
		if len(parent.Rhs) == 1 && len(parent.Lhs) > 1 {
			want := make([]types.Type, len(parent.Lhs))
			for i, lhs := range parent.Lhs {
				want[i] = validType(c.info.TypeOf(lhs))
			}
			return typed(want...), true
		}
		if parent.Tok == token.DEFINE {
			return typed(nil), true
		}
	case *ast.ReturnStmt:
		want, ok := c.funcResults(path)
		if ok && len(parent.Results) == 1 && len(want) > 1 {
			return typed(want...), true
		}
	}
	t := c.expectedType(append([]ast.Node{call}, path...))
	if t == nil {
		return nil, false
	}
	return typed(t), true
}

// paramNameFor names a parameter receiving arg.
func paramNameFor(arg ast.Expr, t types.Type) string {
	switch arg := ast.Unparen(arg).(type) {
	case *ast.Ident:
		if arg.Name != identTrue && arg.Name != identFalse && arg.Name != identNil {
			return arg.Name
		}
	case *ast.SelectorExpr:
		return lowerFirst(arg.Sel.Name)
	case *ast.UnaryExpr:
		if arg.Op == token.AND {
			return paramNameFor(arg.X, t)
		}
	}
	return typeBasedName(t)
}

func typeBasedName(t types.Type) string {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	switch t := t.(type) {
	case *types.Named:
		if t.Obj().Name() == "error" {
			return "err"
		}
		return lowerFirst(t.Obj().Name())
	case *types.Basic:
		switch {
		case t.Info()&types.IsString != 0:
			return "s"
		case t.Info()&types.IsInteger != 0:
			return "i"
		case t.Info()&types.IsBoolean != 0:
			return "b"
		case t.Info()&types.IsFloat != 0:
			return "f"
		}
	case *types.Slice:
		return typeBasedName(t.Elem()) + "s"
	}
	return "arg"
}

func lowerFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToLower(r)) + s[n:]
}

// funcText spells a generated function declaration with a panicking body.
func funcText(imports *importSet, receiver, name string, params, results []genParam) (string, error) {
	var b strings.Builder
	b.WriteString("func ")
	if receiver != "" {
		b.WriteString("(" + receiver + ") ")
	}
	b.WriteString(name + "(")
	for i, p := range params {
		if i > 0 {
			b.WriteString(", ")
		}
		t, err := imports.typeString(p.typ)
		if err != nil {
			return "", err
		}
		if p.name != "" {
			b.WriteString(p.name + " ")
		}
		b.WriteString(t)
	}
	b.WriteString(")")
	var out []string
	for _, r := range results {
		t, err := imports.typeString(r.typ)
		if err != nil {
			return "", err
		}
		if r.name != "" {
			t = r.name + " " + t
		}
		out = append(out, t)
	}
	switch {
	case len(out) == 0:
	case len(out) == 1 && results[0].name == "":
		b.WriteString(" " + out[0])
	default:
		b.WriteString(" (" + strings.Join(out, ", ") + ")")
	}
	b.WriteString(" {\n\tpanic(\"unimplemented\")\n}")
	return b.String(), nil
}

// usesTypeParams reports whether any of the types mentions a type
// parameter, which a new top-level function could not refer to.
func usesTypeParams(ts ...types.Type) bool {
	var m typeParamFinder
	return slices.ContainsFunc(ts, m.has)
}

type typeParamFinder struct{ seen typeutil.Map }

func (f *typeParamFinder) has(t types.Type) bool {
	if t == nil || f.seen.At(t) != nil {
		return false
	}
	f.seen.Set(t, true)
	if m, ok := t.(*types.Map); ok && f.has(m.Key()) {
		return true
	}
	if e, ok := t.(interface{ Elem() types.Type }); ok {
		return f.has(e.Elem())
	}
	switch t := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Signature:
		return f.tuple(t.Params()) || f.tuple(t.Results())
	case *types.Struct:
		for v := range t.Fields() {
			if f.has(v.Type()) {
				return true
			}
		}
	case *types.Named:
		return slices.ContainsFunc(slices.Collect(t.TypeArgs().Types()), f.has)
	case *types.Alias:
		return slices.ContainsFunc(slices.Collect(t.TypeArgs().Types()), f.has)
	}
	return false
}

func (f *typeParamFinder) tuple(t *types.Tuple) bool {
	for v := range t.Variables() {
		if f.has(v.Type()) {
			return true
		}
	}
	return false
}

func (c *actionContext) createFunction(site diagnosticSite, id *ast.Ident, call *ast.CallExpr) {
	params, results, ok := c.signatureFromCall(call, site.path[2:])
	if !ok || slices.ContainsFunc(slices.Concat(params, results), func(p genParam) bool { return usesTypeParams(p.typ) }) {
		return
	}
	decl := c.topDecl(call.Pos())
	if decl == nil {
		return
	}
	c.fix(site, "Create function "+id.Name, func(context.Context) ([]FileChange, error) {
		imports := c.imports()
		text, err := funcText(imports, "", id.Name, params, results)
		if err != nil {
			return nil, err
		}
		edits := []Edit{c.edit(decl.End(), decl.End(), "\n\n"+text)}
		return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
	})
}

func (c *actionContext) topDecl(pos token.Pos) ast.Decl {
	for _, d := range c.file.Decls {
		if d.Pos() <= pos && pos < d.End() {
			return d
		}
	}
	return nil
}

// declarationFile returns the checked file declaring obj and the top-level
// declaration holding it.
func (c *actionContext) declarationFile(obj types.Object) (*ast.File, ast.Decl) {
	for _, f := range c.cp.Files() {
		if f.FileStart > obj.Pos() || obj.Pos() >= f.FileEnd {
			continue
		}
		for _, d := range f.Decls {
			if d.Pos() <= obj.Pos() && obj.Pos() < d.End() {
				return f, d
			}
		}
	}
	return nil, nil
}

// appendAfter adds text after decl of file, along with the imports it needs.
func (c *actionContext) appendAfter(file *ast.File, decl ast.Decl, build func(*importSet) (string, error)) ([]FileChange, error) {
	tf := c.fset.File(file.Pos())
	source, ok := c.cp.FileText(tf.Name())
	if !ok || ast.IsGenerated(file) {
		return nil, unsafef("cannot edit %s", tf.Name())
	}
	imports := &importSet{file: file, info: c.info, pkg: c.pkg}
	text, err := build(imports)
	if err != nil {
		return nil, err
	}
	end := tf.Offset(decl.End())
	edits := []Edit{{Range: Range{StartOffset: end, EndOffset: end}, NewText: "\n\n" + text}}
	out, err := rewriteSource(tf.Name(), source, append(edits, imports.edits(tf, source)...))
	if err != nil {
		return nil, err
	}
	return []FileChange{{File: tf.Name(), Edits: out, Before: source}}, nil
}

// localNamed returns the defined type behind t, possibly through one
// pointer, if this package declares it.
func (c *actionContext) localNamed(t types.Type) (named *types.Named, pointer, ok bool) {
	if t == nil {
		return nil, false, false
	}
	if p, isPtr := types.Unalias(t).(*types.Pointer); isPtr {
		t, pointer = p.Elem(), true
	}
	named, ok = types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() != c.pkg || types.IsInterface(named) {
		return nil, false, false
	}
	return named, pointer, true
}

// receiver returns the receiver name and type text for a new method of
// named, following its existing methods.
func receiverText(named *types.Named, pointer bool) (name, typ string) {
	for m := range named.Methods() {
		recv := m.Signature().Recv()
		if _, isPtr := recv.Type().(*types.Pointer); isPtr {
			pointer = true
		}
		if recv.Name() != "" && recv.Name() != "_" {
			name = recv.Name()
		}
	}
	if name == "" {
		r, _ := utf8.DecodeRuneInString(named.Obj().Name())
		name = string(unicode.ToLower(r))
	}
	typ = named.Obj().Name()
	if tparams := named.TypeParams(); tparams.Len() > 0 {
		var args []string
		for tp := range tparams.TypeParams() {
			args = append(args, tp.Obj().Name())
		}
		typ += "[" + strings.Join(args, ", ") + "]"
	}
	if pointer {
		typ = "*" + typ
	}
	return name, typ
}

// declareCalledMethod offers to declare a method a call expects of a type of
// this package.
func (c *actionContext) declareCalledMethod(site diagnosticSite) {
	sel, at := enclosing[*ast.SelectorExpr](site.path)
	if sel == nil || at+1 >= len(site.path) {
		return
	}
	call, ok := site.path[at+1].(*ast.CallExpr)
	if !ok || call.Fun != sel {
		return
	}
	named, pointer, ok := c.localNamed(c.info.TypeOf(sel.X))
	if !ok || named.TypeParams().Len() > 0 {
		return
	}
	if obj, _, _ := types.LookupFieldOrMethod(named, true, c.pkg, sel.Sel.Name); obj != nil {
		return
	}
	params, results, ok := c.signatureFromCall(call, site.path[at+2:])
	if !ok {
		return
	}
	file, decl := c.declarationFile(named.Obj())
	if decl == nil {
		return
	}
	title := fmt.Sprintf("Declare missing method %s.%s", named.Obj().Name(), sel.Sel.Name)
	c.fix(site, title, func(context.Context) ([]FileChange, error) {
		return c.appendAfter(file, decl, func(imports *importSet) (string, error) {
			name, typ := receiverText(named, pointer)
			params = slices.Clone(params)
			for i := range params {
				if params[i].name == name {
					params[i].name += "Arg"
				}
			}
			return funcText(imports, name+" "+typ, sel.Sel.Name, params, results)
		})
	})
}

// stubInterface offers to declare the methods a value of a local type lacks
// to be used as the interface its context requires.
func (c *actionContext) stubInterface(site diagnosticSite) {
	for i, n := range site.path {
		e, ok := n.(ast.Expr)
		if !ok {
			continue
		}
		want := c.expectedType(site.path[i:])
		if want == nil || !types.IsInterface(want) {
			continue
		}
		named, pointer, ok := c.localNamed(c.info.TypeOf(e))
		if !ok || named.TypeParams().Len() > 0 {
			continue
		}
		missing, ok := c.missingMethods(named, pointer, want)
		if !ok || len(missing) == 0 {
			return
		}
		file, decl := c.declarationFile(named.Obj())
		if decl == nil {
			return
		}
		iface := types.TypeString(want, qualifier(c.pkg))
		c.fix(site, "Declare missing methods of "+iface, func(context.Context) ([]FileChange, error) {
			return c.appendAfter(file, decl, func(imports *importSet) (string, error) {
				return stubText(imports, named, pointer, iface, missing)
			})
		})
		return
	}
}

// missingMethods returns the methods of iface that named lacks. ok is false
// if adding methods cannot make it implement iface: a method exists with a
// different signature, clashes with a field, or cannot be declared here.
func (c *actionContext) missingMethods(named *types.Named, pointer bool, iface types.Type) ([]*types.Func, bool) {
	u, ok := iface.Underlying().(*types.Interface)
	if !ok || !u.IsMethodSet() {
		return nil, false
	}
	var missing []*types.Func
	for m := range u.Methods() {
		obj, _, _ := types.LookupFieldOrMethod(named, true, m.Pkg(), m.Name())
		switch obj := obj.(type) {
		case nil:
			if !m.Exported() && m.Pkg() != c.pkg {
				return nil, false
			}
			missing = append(missing, m)
		case *types.Func:
			if !types.Identical(obj.Type(), m.Type()) {
				return nil, false
			}
			_, ptrRecv := obj.Signature().Recv().Type().(*types.Pointer)
			if ptrRecv && !pointer {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return missing, true
}

func stubText(imports *importSet, named *types.Named, pointer bool, iface string, missing []*types.Func) (string, error) {
	// A method added for a value must not take a pointer receiver.
	name, typ := receiverText(named, pointer)
	if !pointer {
		typ = strings.TrimPrefix(typ, "*")
	}
	var decls []string
	for _, m := range missing {
		sig := m.Signature()
		var params []genParam
		for i := range sig.Params().Len() {
			v := sig.Params().At(i)
			p := genParam{name: v.Name(), typ: v.Type()}
			if p.name == name {
				p.name += "Arg"
			}
			params = append(params, p)
		}
		var results []genParam
		for v := range sig.Results().Variables() {
			r := genParam{name: v.Name(), typ: v.Type()}
			if r.name == name {
				r.name += "Res"
			}
			results = append(results, r)
		}
		text, err := funcText(imports, name+" "+typ, m.Name(), params, results)
		if err != nil {
			return "", err
		}
		if sig.Variadic() {
			last, ok := params[len(params)-1].typ.(*types.Slice)
			if !ok {
				return "", unsafef("cannot spell the variadic parameter of %s", m.Name())
			}
			written, err := imports.typeString(last)
			if err != nil {
				return "", err
			}
			elem, err := imports.typeString(last.Elem())
			if err != nil {
				return "", err
			}
			head, _, _ := strings.Cut(text, "{\n")
			i := strings.LastIndex(head, written)
			text = text[:i] + "..." + elem + text[i+len(written):]
		}
		decls = append(decls, fmt.Sprintf("// %s implements %s.\n%s", m.Name(), iface, text))
	}
	return strings.Join(decls, "\n\n"), nil
}
