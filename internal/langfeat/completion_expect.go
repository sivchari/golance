package langfeat

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"github.com/sivchari/golance/internal/typecheck"
)

// typeKind is a set of underlying type shapes, expected where no single type
// is.
type typeKind uint32

const (
	kindSlice typeKind = 1 << iota
	kindArray
	kindMap
	kindChan
	kindString
	kindInteger
	kindNumeric
	kindComplex
	kindFunc
	kindRangeFunc
	// What only a format verb asks for.
	kindBool
	kindFloat
	kindBytes
	kindPointer
	kindInterface
	kindStringer
	kindError
)

// typeMod is an operator standing between the cursor and the expected type,
// applied to a candidate's type before comparing.
type typeMod uint8

const (
	modReference typeMod = iota // "&" precedes the cursor
	modDeref                    // "*" precedes the cursor
	modReceive                  // "<-" precedes the cursor
)

// expectation is what the surroundings of the cursor require of the
// expression or type being completed.
type expectation struct {
	typ types.Type
	// variadic marks typ as the element of a variadic parameter.
	variadic bool
	// spread marks the place a slice of typ can be spread: the first of the
	// variadic arguments, with none after it.
	spread bool
	// assignees are the types wanted from one call returning several
	// results: a call returning another number of them is ranked down.
	assignees []types.Type
	// variadicAssignees lets the last of them take any number of results.
	variadicAssignees bool
	kinds             typeKind
	// mods are applied to a candidate's type, innermost first.
	mods []typeMod
	// name is the parameter, field or variable being filled.
	name string
	// free are the type parameters of typ that are yet to be inferred.
	free []*types.TypeParam
	// convertTo is the target of the conversion the cursor is inside.
	convertTo types.Type
	// used are the constants earlier switch cases already list.
	used map[types.Object]bool
	// call requires a call expression, as go and defer statements do.
	call bool

	// The remaining fields describe a position naming a type.
	wantType bool
	// stars counts the "*" written before the type.
	stars          int
	assertableFrom types.Type
	comparable     bool
	seenTypes      []types.Type
	// literalHead marks a type that heads a composite literal.
	literalHead bool
}

// hasType reports whether e names a type specific enough to rank by.
func (e *expectation) hasType() bool {
	if e.typ == nil {
		return false
	}
	if tp, ok := types.Unalias(e.typ).(*types.TypeParam); ok {
		iface, ok := tp.Underlying().(*types.Interface)
		return !ok || !isUnconstrained(iface)
	}
	iface, ok := e.typ.Underlying().(*types.Interface)
	return !ok || !iface.Empty()
}

func isUnconstrained(iface *types.Interface) bool {
	return iface.NumMethods() == 0 && iface.NumEmbeddeds() == 0
}

// expectation returns what the parent of the view's i'th enclosing node
// requires of it.
func (c *completer) expectation(i int) expectation {
	p := c.view.path
	if i+1 >= len(p) {
		return expectation{}
	}
	child := p[i]
	if t, ok := c.typePosition(i); ok {
		return t
	}
	if stmt, ok := p[i+1].(ast.Stmt); ok {
		return c.statementExpectation(stmt, child, i+1)
	}
	if expr, ok := p[i+1].(ast.Expr); ok {
		return c.expressionExpectation(expr, child, i+1)
	}
	if spec, ok := p[i+1].(*ast.ValueSpec); ok {
		return c.valueSpecExpectation(spec, child)
	}
	return expectation{}
}

// expressionExpectation handles a child of the expression expr, which is the
// view's i'th enclosing node.
func (c *completer) expressionExpectation(expr ast.Expr, child ast.Node, i int) expectation {
	switch n := expr.(type) {
	case *ast.ParenExpr:
		return c.expectation(i)
	case *ast.SelectorExpr:
		// Either half stands for the whole selector.
		return c.expectation(i)
	case *ast.UnaryExpr:
		return c.unaryExpectation(n, i)
	case *ast.StarExpr:
		e := c.expectation(i)
		e.mods = append([]typeMod{modDeref}, e.mods...)
		return e
	case *ast.BinaryExpr:
		return c.binaryExpectation(n, child, i)
	case *ast.KeyValueExpr:
		return c.keyValueExpectation(n, child, i)
	case *ast.CompositeLit:
		return c.elementExpectation(n, child, i)
	case *ast.CallExpr:
		return c.callExpectation(n, child, i)
	case *ast.IndexExpr:
		if ast.Node(n.Index) == child {
			return c.indexExpectation(n.X)
		}
		// What is indexed stands where the expression does.
		return c.expectation(i)
	case *ast.SliceExpr:
		if ast.Node(n.X) != child {
			return expectation{typ: types.Typ[types.Int]}
		}
		return c.expectation(i)
	}
	return expectation{}
}

// statementExpectation handles a child of the statement stmt, which is the
// view's i'th enclosing node.
func (c *completer) statementExpectation(stmt ast.Stmt, child ast.Node, i int) expectation {
	switch n := stmt.(type) {
	case *ast.ExprStmt:
		return c.expectation(i)
	case *ast.AssignStmt:
		return c.assignExpectation(n, child)
	case *ast.ReturnStmt:
		return c.returnExpectation(n, child)
	case *ast.SendStmt:
		return c.sendExpectation(n, child)
	case *ast.CaseClause:
		if nodeIndex(n.List, child) >= 0 {
			return c.caseExpectation(n, i)
		}
	case *ast.RangeStmt:
		if ast.Node(n.X) == child {
			e := expectation{kinds: kindSlice | kindArray | kindMap | kindString | kindRangeFunc}
			// A channel or an integer gives one value a turn.
			if n.Value == nil {
				e.kinds |= kindChan | kindInteger
			}
			return e
		}
	case *ast.DeferStmt, *ast.GoStmt:
		return expectation{kinds: kindFunc, call: true}
	case *ast.IncDecStmt:
		return expectation{kinds: kindNumeric}
	}
	return expectation{}
}

// callExpectation handles the function or an argument of the call that is
// the view's i'th enclosing node.
func (c *completer) callExpectation(call *ast.CallExpr, child ast.Node, i int) expectation {
	if ast.Node(call.Fun) == child {
		// The function is wanted for what its result will be, which the
		// operators before the call apply to. No "&" can: a result is not
		// addressable.
		e := c.expectation(i)
		e.mods = slices.DeleteFunc(slices.Clone(e.mods), func(m typeMod) bool { return m == modReference })
		return e
	}
	if arg := nodeIndex(call.Args, child); arg >= 0 {
		return c.argExpectation(call, arg, i)
	}
	return expectation{}
}

func (c *completer) valueSpecExpectation(spec *ast.ValueSpec, child ast.Node) expectation {
	j := nodeIndex(spec.Values, child)
	if j < 0 || spec.Type == nil {
		return expectation{}
	}
	e := expectation{typ: c.typeOf(spec.Type)}
	if j < len(spec.Names) {
		e.name = spec.Names[j].Name
	}
	return e
}

func (c *completer) sendExpectation(send *ast.SendStmt, child ast.Node) expectation {
	if ast.Node(send.Value) != child {
		return expectation{kinds: kindChan}
	}
	if t := c.typeOf(send.Chan); t != nil {
		if ch, ok := t.Underlying().(*types.Chan); ok {
			return expectation{typ: ch.Elem()}
		}
	}
	return expectation{}
}

// nodeIndex returns child's index in list, or -1.
func nodeIndex(list []ast.Expr, child ast.Node) int {
	return slices.IndexFunc(list, func(e ast.Expr) bool { return ast.Node(e) == child })
}

// typePosition returns the expectation of the view's i'th enclosing node if
// it names a type.
func (c *completer) typePosition(i int) (expectation, bool) {
	child := c.view.path[i]
	want := expectation{wantType: true}
	switch n := c.view.path[i+1].(type) {
	case *ast.Field:
		return want, ast.Node(n.Type) == child
	case *ast.ValueSpec:
		return want, n.Type != nil && ast.Node(n.Type) == child
	case *ast.TypeSpec:
		return want, ast.Node(n.Type) == child
	case *ast.Ellipsis, *ast.ChanType, *ast.ArrayType, *ast.MapType:
		return elementPosition(n, child)
	case *ast.SelectorExpr:
		// Either half of a qualified name is where the whole of it is.
		return c.typePosition(i + 1)
	case *ast.StarExpr:
		t, ok := c.typePosition(i + 1)
		t.stars++
		return t, ok
	case *ast.CompositeLit:
		return c.literalHeadPosition(n, child, i+1)
	case *ast.TypeAssertExpr:
		if ast.Node(n.Type) != child {
			return expectation{}, false
		}
		want.assertableFrom = c.typeOf(n.X)
		return want, true
	case *ast.CaseClause:
		return c.typeCasePosition(n, child, i+1)
	case *ast.IndexExpr:
		return want, c.isTypeArg(n.X, child)
	case *ast.IndexListExpr:
		return want, c.isTypeArg(n.X, child)
	}
	return expectation{}, false
}

// elementPosition returns the expectation of child if it names a type n is
// made of.
func elementPosition(n, child ast.Node) (expectation, bool) {
	want := expectation{wantType: true}
	switch n := n.(type) {
	case *ast.ArrayType:
		return want, ast.Node(n.Elt) == child
	case *ast.MapType:
		want.comparable = ast.Node(n.Key) == child
	}
	return want, true
}

// isTypeArg reports whether child, in the brackets after e, is a type
// argument: e names a generic type or function.
func (c *completer) isTypeArg(e ast.Expr, child ast.Node) bool {
	if ast.Node(e) == child {
		return false
	}
	if c.isTypeExpr(e) {
		return true
	}
	fn, ok := c.objectOf(e).(*types.Func)
	return ok && fn.Signature().TypeParams().Len() > 0
}

// literalHeadPosition handles the type heading the composite literal that is
// the view's i'th enclosing node.
func (c *completer) literalHeadPosition(lit *ast.CompositeLit, child ast.Node, i int) (expectation, bool) {
	if lit.Type == nil || ast.Node(lit.Type) != child {
		return expectation{}, false
	}
	want := expectation{wantType: true, literalHead: true}
	if outer := c.expectation(i); outer.typ != nil {
		want.typ = outer.typ
		if ptr, ok := outer.typ.Underlying().(*types.Pointer); ok {
			want.typ = ptr.Elem()
		} else if slices.Contains(outer.mods, modReference) {
			// The "&" is there already: the type has only to implement the
			// interface once a pointer to it.
			want.stars = 1
		}
	}
	return want, true
}

// typeCasePosition handles a type listed by a type switch's case clause, the
// view's i'th enclosing node.
func (c *completer) typeCasePosition(clause *ast.CaseClause, child ast.Node, i int) (expectation, bool) {
	if i+2 >= len(c.view.path) || nodeIndex(clause.List, child) < 0 {
		return expectation{}, false
	}
	sw, ok := c.view.path[i+2].(*ast.TypeSwitchStmt)
	if !ok {
		return expectation{}, false
	}
	want := expectation{wantType: true}
	ast.Inspect(sw.Assign, func(m ast.Node) bool {
		if a, ok := m.(*ast.TypeAssertExpr); ok {
			want.assertableFrom = c.typeOf(a.X)
			return false
		}
		return true
	})
	for _, stmt := range sw.Body.List {
		other, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, e := range other.List {
			if ast.Node(e) == child {
				continue
			}
			if t := c.typeOf(e); t != nil {
				want.seenTypes = append(want.seenTypes, t)
			}
		}
	}
	return want, true
}

func (c *completer) unaryExpectation(n *ast.UnaryExpr, i int) expectation {
	// Only "&" and "<-" say anything of their own: what is around the other
	// operators decides.
	e := c.expectation(i)
	switch n.Op {
	case token.AND:
		e.mods = append([]typeMod{modReference}, e.mods...)
	case token.ARROW:
		e.mods = append([]typeMod{modReceive}, e.mods...)
	}
	return e
}

func (c *completer) binaryExpectation(n *ast.BinaryExpr, child ast.Node, i int) expectation {
	other := n.X
	if ast.Node(n.X) == child {
		other = n.Y
	}
	switch n.Op {
	case token.LAND, token.LOR:
		// Either side is often composed from non-boolean candidates.
		return expectation{}
	case token.SHL, token.SHR:
		if ast.Node(n.Y) == child {
			return expectation{typ: types.Typ[types.Int]}
		}
		return c.expectation(i)
	}
	t := c.typeOf(other)
	switch n.Op {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
		if t == types.Typ[types.UntypedNil] {
			return expectation{}
		}
		return expectation{typ: t}
	}
	if t == nil || isUntypedType(t) {
		if outer := c.expectation(i); outer.typ != nil {
			return expectation{typ: outer.typ}
		}
	}
	return expectation{typ: t}
}

func isUntypedType(t types.Type) bool {
	b, ok := t.(*types.Basic)
	return ok && b.Info()&types.IsUntyped != 0
}

// literalType returns the type of the composite literal that is the view's
// i'th enclosing node.
func (c *completer) literalType(lit *ast.CompositeLit, i int) types.Type {
	var t types.Type
	if lit.Type != nil {
		t = c.typeOf(lit.Type)
	} else if orig, ok := c.original(lit).(*ast.CompositeLit); ok {
		t = c.info.TypeOf(orig)
	}
	if !validType(t) {
		t = c.expectation(i).typ
	}
	if t == nil {
		return nil
	}
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	return t
}

// keyValueExpectation handles the key or value of an element of a composite
// literal, the KeyValueExpr being the view's i'th enclosing node.
func (c *completer) keyValueExpectation(kv *ast.KeyValueExpr, child ast.Node, i int) expectation {
	if i+1 >= len(c.view.path) {
		return expectation{}
	}
	lit, ok := c.view.path[i+1].(*ast.CompositeLit)
	if !ok {
		return expectation{}
	}
	t := c.literalType(lit, i+1)
	if t == nil {
		return expectation{}
	}
	isValue := ast.Node(kv.Value) == child
	switch u := t.Underlying().(type) {
	case *types.Struct:
		key, ok := kv.Key.(*ast.Ident)
		if !isValue || !ok {
			return expectation{}
		}
		for f := range u.Fields() {
			if f.Name() == key.Name {
				return expectation{typ: f.Type(), name: f.Name()}
			}
		}
	case *types.Map:
		if isValue {
			return expectation{typ: u.Elem()}
		}
		return expectation{typ: u.Key()}
	case *types.Slice:
		return elementOrIndex(isValue, u.Elem())
	case *types.Array:
		return elementOrIndex(isValue, u.Elem())
	}
	return expectation{}
}

func elementOrIndex(isValue bool, elem types.Type) expectation {
	if isValue {
		return expectation{typ: elem}
	}
	return expectation{typ: types.Typ[types.Int]}
}

// elementExpectation handles an unkeyed element of the composite literal
// that is the view's i'th enclosing node.
func (c *completer) elementExpectation(lit *ast.CompositeLit, child ast.Node, i int) expectation {
	j := nodeIndex(lit.Elts, child)
	if j < 0 {
		return expectation{}
	}
	t := c.literalType(lit, i)
	if t == nil {
		return expectation{}
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		if j < u.NumFields() {
			return expectation{typ: u.Field(j).Type(), name: u.Field(j).Name()}
		}
	case *types.Slice:
		return expectation{typ: u.Elem()}
	case *types.Array:
		return expectation{typ: u.Elem()}
	case *types.Map:
		return expectation{typ: u.Key()}
	}
	return expectation{}
}

func (c *completer) assignExpectation(n *ast.AssignStmt, child ast.Node) expectation {
	j := nodeIndex(n.Rhs, child)
	if j < 0 {
		return expectation{}
	}
	if n.Tok == token.SHL_ASSIGN || n.Tok == token.SHR_ASSIGN {
		return expectation{typ: types.Typ[types.Int]}
	}
	var e expectation
	// Assigning a variable to itself is never wanted.
	if n.Tok == token.ASSIGN && j < len(n.Lhs) && c.view.ident != nil && child == ast.Node(c.view.ident) {
		if id, ok := n.Lhs[j].(*ast.Ident); ok {
			if obj := c.objectOf(id); obj != nil {
				e.used = map[types.Object]bool{obj: true}
			}
		}
	}
	k := min(j, len(n.Lhs)-1)
	if len(n.Rhs) == 1 {
		for _, lhs := range n.Lhs {
			e.assignees = append(e.assignees, c.operandType(lhs))
		}
	} else {
		e.assignees = []types.Type{c.operandType(n.Lhs[k])}
	}
	e.typ = c.assigneeType(n, k)
	e.name = exprName(n.Lhs[k])
	return e
}

// operandType returns the type the checker gave the left operand, or nil.
func (c *completer) operandType(lhs ast.Expr) types.Type {
	if id, ok := lhs.(*ast.Ident); ok {
		// A new name, blank or not, has the type of what is now assigned to it.
		if obj := c.objectOf(id); obj != nil && validType(obj.Type()) {
			return obj.Type()
		}
		return nil
	}
	return c.typeOf(lhs)
}

// assigneeType returns the type n's k'th left operand takes a value of, or
// nil if it takes its type from the right side.
func (c *completer) assigneeType(n *ast.AssignStmt, k int) types.Type {
	id, ok := n.Lhs[k].(*ast.Ident)
	if !ok || n.Tok != token.DEFINE {
		return c.typeOf(n.Lhs[k])
	}
	// A name declared here says nothing about the value wanted: only one
	// declared before does.
	if orig, ok := c.original(id).(*ast.Ident); ok {
		if obj := c.info.Uses[orig]; obj != nil && validType(obj.Type()) {
			return obj.Type()
		}
	}
	return nil
}

// exprName returns the last name of an identifier or selector chain.
func exprName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		if x.Name == "_" {
			return ""
		}
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

// enclosingResults returns the result parameters of the function around the
// cursor, one entry per result.
func (c *completer) enclosingResults() (results []result, ok bool) {
	for _, n := range c.view.path {
		var ft *ast.FuncType
		switch f := n.(type) {
		case *ast.FuncDecl:
			ft = f.Type
		case *ast.FuncLit:
			ft = f.Type
		default:
			continue
		}
		if ft.Results == nil {
			return nil, true
		}
		for _, field := range ft.Results.List {
			t := c.typeOf(field.Type)
			if len(field.Names) == 0 {
				results = append(results, result{typ: t})
			}
			for _, name := range field.Names {
				results = append(results, result{typ: t, name: name.Name})
			}
		}
		return results, true
	}
	return nil, false
}

type result struct {
	typ  types.Type
	name string
}

func (c *completer) returnExpectation(n *ast.ReturnStmt, child ast.Node) expectation {
	j := nodeIndex(n.Results, child)
	results, ok := c.enclosingResults()
	if j < 0 || !ok || j >= len(results) {
		return expectation{}
	}
	e := expectation{typ: results[j].typ, name: results[j].name}
	if len(n.Results) == 1 && len(results) > 1 {
		for _, r := range results {
			e.assignees = append(e.assignees, r.typ)
		}
	}
	return e
}

func (c *completer) indexExpectation(x ast.Expr) expectation {
	t := c.typeOf(x)
	if t == nil {
		return expectation{}
	}
	switch u := t.Underlying().(type) {
	case *types.Map:
		return expectation{typ: u.Key()}
	case *types.Slice, *types.Array, *types.Pointer:
		return expectation{typ: types.Typ[types.Int]}
	case *types.Basic:
		if u.Info()&types.IsString != 0 {
			return expectation{typ: types.Typ[types.Int]}
		}
	case *types.Signature:
		// An explicit instantiation of a generic function.
		return expectation{wantType: true}
	}
	return expectation{}
}

// caseExpectation handles an expression of the case clause that is the
// view's i'th enclosing node.
func (c *completer) caseExpectation(clause *ast.CaseClause, i int) expectation {
	if i+2 >= len(c.view.path) {
		return expectation{}
	}
	sw, ok := c.view.path[i+2].(*ast.SwitchStmt)
	if !ok {
		return expectation{}
	}
	if sw.Tag == nil {
		return expectation{}
	}
	e := expectation{typ: c.typeOf(sw.Tag), used: map[types.Object]bool{}}
	// The tag itself matches every case it could be compared with.
	if obj := c.objectOf(sw.Tag); obj != nil {
		e.used[obj] = true
	}
	for _, stmt := range sw.Body.List {
		other, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, x := range other.List {
			if other == clause && c.view.containsCursor(x) {
				continue
			}
			if obj := c.objectOf(x); obj != nil {
				e.used[obj] = true
			}
		}
	}
	return e
}

// argExpectation handles argument j of the call that is the view's i'th
// enclosing node.
func (c *completer) argExpectation(call *ast.CallExpr, j, i int) expectation {
	fun := ast.Unparen(call.Fun)
	if b, ok := c.objectOf(fun).(*types.Builtin); ok {
		return c.builtinExpectation(b.Name(), call, j, i)
	}
	if c.isTypeExpr(fun) {
		return expectation{convertTo: c.typeOf(fun)}
	}
	sig := c.calleeSignature(fun)
	if sig == nil {
		return expectation{}
	}
	e, ok := paramExpectation(sig, call, j)
	if ok && sig.TypeParams().Len() > 0 {
		c.inferTypeArgs(&e, sig, call, j, i)
	}
	if ok && e.variadic {
		e.kinds |= c.printfKinds(fun, sig, call, j)
	}
	return e
}

// calleeSignature returns the signature of the function fun. A generic
// function that fun does not instantiate comes back generic, to be inferred
// from the arguments other than the one being typed, which the checker could
// not do.
func (c *completer) calleeSignature(fun ast.Expr) *types.Signature {
	if fn, ok := c.objectOf(fun).(*types.Func); ok && !isInstantiation(fun) {
		if sig := fn.Origin().Signature(); sig.TypeParams().Len() > 0 {
			return sig
		}
	}
	t := c.typeOf(fun)
	if t == nil {
		return nil
	}
	sig, _ := t.Underlying().(*types.Signature)
	return sig
}

// paramExpectation returns what sig requires of call's j'th argument.
func paramExpectation(sig *types.Signature, call *ast.CallExpr, j int) (expectation, bool) {
	n := sig.Params().Len()
	var e expectation
	switch {
	case sig.Variadic() && j >= n-1:
		param := sig.Params().At(n - 1)
		e.typ, e.name = param.Type(), param.Name()
		if slice, ok := e.typ.Underlying().(*types.Slice); ok && !call.Ellipsis.IsValid() {
			e.typ, e.variadic = slice.Elem(), true
			e.spread = j == n-1 && len(call.Args) <= n
		}
	case j < n:
		param := sig.Params().At(j)
		e.typ, e.name = param.Type(), param.Name()
	default:
		return expectation{}, false
	}
	if len(call.Args) <= 1 && j == 0 {
		// The one argument may be a call supplying every parameter.
		for v := range sig.Params().Variables() {
			e.assignees = append(e.assignees, v.Type())
		}
		e.variadicAssignees = sig.Variadic()
	}
	return e, true
}

func isInstantiation(fun ast.Expr) bool {
	switch fun.(type) {
	case *ast.IndexExpr, *ast.IndexListExpr:
		return true
	}
	return false
}

// inferTypeArgs substitutes into e the type arguments of generic sig implied
// by call's other arguments and by what the call's result must be.
func (c *completer) inferTypeArgs(e *expectation, sig *types.Signature, call *ast.CallExpr, skip, i int) {
	params := make([]*types.TypeParam, 0, sig.TypeParams().Len())
	for tp := range sig.TypeParams().TypeParams() {
		params = append(params, tp)
	}
	u := newUnifier(params)
	n := sig.Params().Len()
	for k, arg := range call.Args {
		if k == skip || n == 0 {
			continue
		}
		var want types.Type
		switch {
		case sig.Variadic() && k >= n-1:
			if s, ok := sig.Params().At(n - 1).Type().(*types.Slice); ok {
				want = s.Elem()
			}
		case k < n:
			want = sig.Params().At(k).Type()
		}
		if t := c.typeOf(arg); want != nil && t != nil {
			u.unify(want, types.Default(t))
		}
	}
	if sig.Results().Len() == 1 {
		if outer := c.expectation(i); outer.typ != nil {
			u.unify(sig.Results().At(0).Type(), outer.typ)
		}
	}
	e.typ = u.substitute(e.typ)
	for _, tp := range params {
		if u.bound[tp] == nil {
			e.free = append(e.free, tp)
		}
	}
}

// Builtins completion treats specially.
const (
	builtinAppend  = "append"
	builtinCap     = "cap"
	builtinComplex = "complex"
	builtinImag    = "imag"
	builtinLen     = "len"
	builtinMake    = "make"
	builtinMax     = "max"
	builtinMin     = "min"
	builtinNew     = "new"
	builtinReal    = "real"
	builtinRecover = "recover"
	nilName        = "nil"
	// errorName is the predeclared error type, and errVarName what a variable
	// holding one is called.
	errorName  = "error"
	errVarName = "err"
)

// builtinKinds are the shapes the builtins' single argument may have.
var builtinKinds = map[string]typeKind{
	builtinLen:  kindSlice | kindArray | kindMap | kindString | kindChan,
	builtinCap:  kindSlice | kindArray | kindChan,
	"close":     kindChan,
	"clear":     kindSlice | kindMap,
	builtinReal: kindComplex,
	builtinImag: kindComplex,
}

// builtinExpectation handles argument j of a call to the builtin name, the
// call being the view's i'th enclosing node.
func (c *completer) builtinExpectation(name string, call *ast.CallExpr, j, i int) expectation {
	switch name {
	case builtinMake:
		if j > 0 {
			return expectation{typ: types.Typ[types.Int]}
		}
		return expectation{typ: c.expectation(i).typ, wantType: true, kinds: kindSlice | kindMap | kindChan}
	case builtinNew:
		return c.newExpectation(i)
	case builtinAppend:
		return c.appendExpectation(call, j, i)
	case "delete":
		if j == 0 {
			return expectation{kinds: kindMap}
		}
		if m, ok := underlyingOf(c.argType(call, 0)).(*types.Map); ok {
			return expectation{typ: m.Key()}
		}
	case "copy":
		if j == 0 {
			return expectation{kinds: kindSlice}
		}
		return expectation{typ: c.argType(call, 0)}
	case builtinMin, builtinMax:
		return c.minMaxExpectation(call, j, i)
	case builtinComplex:
		return expectation{typ: types.Typ[types.Float64]}
	}
	return expectation{kinds: builtinKinds[name]}
}

func (c *completer) argType(call *ast.CallExpr, k int) types.Type {
	if k >= len(call.Args) {
		return nil
	}
	return c.typeOf(call.Args[k])
}

func underlyingOf(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return t.Underlying()
}

func (c *completer) newExpectation(i int) expectation {
	e := expectation{wantType: true}
	if ptr, ok := underlyingOf(c.expectation(i).typ).(*types.Pointer); ok {
		e.typ = ptr.Elem()
	}
	return e
}

func (c *completer) appendExpectation(call *ast.CallExpr, j, i int) expectation {
	if j == 0 {
		e := c.expectation(i)
		e.kinds |= kindSlice
		return e
	}
	if s, ok := underlyingOf(c.argType(call, 0)).(*types.Slice); ok {
		return expectation{typ: s.Elem(), variadic: true, spread: j == 1 && len(call.Args) <= 2}
	}
	return expectation{}
}

func (c *completer) minMaxExpectation(call *ast.CallExpr, j, i int) expectation {
	for k := range call.Args {
		if t := c.argType(call, k); k != j && t != nil && !isUntypedType(t) {
			return expectation{typ: t}
		}
	}
	return expectation{typ: c.expectation(i).typ}
}

// constantsOf returns pkg's package-level constants of type t.
func constantsOf(pkg *types.Package, t types.Type) []*types.Const {
	var out []*types.Const
	// pkg may be one the check did not import itself, and still being filled.
	typecheck.ReadScopes(func() {
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			if k, ok := scope.Lookup(name).(*types.Const); ok && types.Identical(k.Type(), t) && k.Val().Kind() != constant.Unknown {
				out = append(out, k)
			}
		}
	})
	return out
}
