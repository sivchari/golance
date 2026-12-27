package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

// expectedType returns the type the context of the expression path[0]
// requires of it, or nil if the context does not say.
func (c *actionContext) expectedType(path []ast.Node) types.Type {
	e, ok := path[0].(ast.Expr)
	if !ok {
		return nil
	}
	i := 1
	for i < len(path) {
		p, ok := path[i].(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p
		i++
	}
	if i >= len(path) {
		return nil
	}
	return usableType(c.contextType(e, path[i:]))
}

// usableType returns t, or nil if it is missing or invalid.
func usableType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	if b, ok := t.(*types.Basic); ok && (b.Kind() == types.Invalid || b.Kind() == types.UntypedNil) {
		return nil
	}
	return t
}

// contextType is expectedType for e whose nearest non-parenthesis parent is
// path[0].
func (c *actionContext) contextType(e ast.Expr, path []ast.Node) types.Type {
	switch p := path[0].(type) {
	case *ast.AssignStmt:
		return c.assignedType(e, p)
	case *ast.ValueSpec:
		if p.Type != nil {
			return c.info.TypeOf(p.Type)
		}
	case *ast.ReturnStmt:
		return c.returnType(e, p, path[1:])
	case *ast.CallExpr:
		return c.argumentType(e, p)
	case *ast.BinaryExpr:
		return c.operandType(e, p)
	case *ast.UnaryExpr:
		if p.Op == token.NOT {
			return types.Typ[types.Bool]
		}
	case *ast.IfStmt:
		return conditionType(e, p.Cond)
	case *ast.ForStmt:
		return conditionType(e, p.Cond)
	case *ast.IncDecStmt:
		return types.Typ[types.Int]
	default:
		return c.memberType(e, path)
	}
	return nil
}

// conditionType is bool if e is the condition cond.
func conditionType(e, cond ast.Expr) types.Type {
	if e == cond {
		return types.Typ[types.Bool]
	}
	return nil
}

// memberType is contextType for e as a part of a channel send, an index
// expression or a composite literal.
func (c *actionContext) memberType(e ast.Expr, path []ast.Node) types.Type {
	switch p := path[0].(type) {
	case *ast.SendStmt:
		if ch, ok := underlyingAs[*types.Chan](c.info.TypeOf(p.Chan)); ok && p.Value == e {
			return ch.Elem()
		}
	case *ast.IndexExpr:
		if p.Index != e {
			return nil
		}
		if m, ok := underlyingAs[*types.Map](c.info.TypeOf(p.X)); ok {
			return m.Key()
		}
		return types.Typ[types.Int]
	case *ast.KeyValueExpr:
		if p.Value == e && len(path) > 1 {
			if lit, ok := path[1].(*ast.CompositeLit); ok {
				return c.elementType(lit, p.Key)
			}
		}
	case *ast.CompositeLit:
		if p.Type != e {
			return c.elementType(p, nil)
		}
	}
	return nil
}

func underlyingAs[T types.Type](t types.Type) (T, bool) {
	if t == nil {
		var zero T
		return zero, false
	}
	u, ok := t.Underlying().(T)
	return u, ok
}

func (c *actionContext) assignedType(e ast.Expr, p *ast.AssignStmt) types.Type {
	for i, rhs := range p.Rhs {
		if rhs != e || p.Tok == token.DEFINE {
			continue
		}
		if len(p.Lhs) == len(p.Rhs) {
			return c.info.TypeOf(p.Lhs[i])
		}
	}
	for i, lhs := range p.Lhs {
		if lhs != e {
			continue
		}
		if len(p.Lhs) == len(p.Rhs) {
			return defaulted(c.info.TypeOf(p.Rhs[i]))
		}
		if len(p.Rhs) == 1 {
			if tuple, ok := c.info.TypeOf(p.Rhs[0]).(*types.Tuple); ok && i < tuple.Len() {
				return tuple.At(i).Type()
			}
		}
	}
	return nil
}

// defaulted returns the default type of an untyped constant type.
func defaulted(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return types.Default(t)
}

// funcResults returns the result types of the innermost function on path.
func (c *actionContext) funcResults(path []ast.Node) (results []types.Type, ok bool) {
	var funcType *ast.FuncType
	for _, n := range path {
		switch n := n.(type) {
		case *ast.FuncLit:
			funcType = n.Type
		case *ast.FuncDecl:
			funcType = n.Type
		default:
			continue
		}
		break
	}
	if funcType == nil {
		return nil, false
	}
	if funcType.Results == nil {
		return nil, true
	}
	for _, field := range funcType.Results.List {
		t := usableType(c.info.TypeOf(field.Type))
		if t == nil {
			return nil, false
		}
		for range max(len(field.Names), 1) {
			results = append(results, t)
		}
	}
	return results, true
}

func (c *actionContext) returnType(e ast.Expr, ret *ast.ReturnStmt, path []ast.Node) types.Type {
	results, ok := c.funcResults(path)
	if !ok || len(results) != len(ret.Results) {
		return nil
	}
	for i, r := range ret.Results {
		if r == e {
			return results[i]
		}
	}
	return nil
}

func (c *actionContext) argumentType(e ast.Expr, call *ast.CallExpr) types.Type {
	i := slices.Index(call.Args, e)
	if i < 0 {
		return nil
	}
	if tv, ok := c.info.Types[call.Fun]; ok && tv.IsType() {
		return tv.Type
	}
	sig, ok := underlyingAs[*types.Signature](c.info.TypeOf(call.Fun))
	if !ok {
		return nil
	}
	n := sig.Params().Len()
	switch {
	case sig.Variadic() && i >= n-1:
		last := sig.Params().At(n - 1).Type()
		if call.Ellipsis.IsValid() {
			return last
		}
		if s, ok := last.(*types.Slice); ok {
			return s.Elem()
		}
	case i < n:
		return sig.Params().At(i).Type()
	}
	return nil
}

func (c *actionContext) operandType(e ast.Expr, p *ast.BinaryExpr) types.Type {
	if p.Op == token.LAND || p.Op == token.LOR {
		return types.Typ[types.Bool]
	}
	other := p.X
	if p.X == e {
		other = p.Y
	}
	if p.Op == token.SHL || p.Op == token.SHR {
		return types.Typ[types.Int]
	}
	return defaulted(usableType(c.info.TypeOf(other)))
}

// elementType returns the type of the element of lit stored under key, which
// is nil for an unkeyed element.
func (c *actionContext) elementType(lit *ast.CompositeLit, key ast.Expr) types.Type {
	t := c.info.TypeOf(lit)
	if t == nil {
		return nil
	}
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return u.Elem()
	case *types.Array:
		return u.Elem()
	case *types.Map:
		return u.Elem()
	case *types.Struct:
		id, ok := key.(*ast.Ident)
		if !ok {
			return nil
		}
		for f := range u.Fields() {
			if f.Name() == id.Name {
				return f.Type()
			}
		}
	}
	return nil
}
