package analysis

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

var ptrtoerrorAnalyzer = &goanalysis.Analyzer{
	Name:     namePtrToError,
	Doc:      "detect inconsistent conversions of concrete types to error",
	URL:      goplsAnalysisDocs + namePtrToError,
	Requires: []*goanalysis.Analyzer{inspect.Analyzer},
	Run:      runPtrToError,
}

var errorInterface, _ = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// errorConversion is one place a concrete type becomes an error.
type errorConversion struct {
	pos, end token.Pos
	pointer  bool
}

// errorForms is the conversions to error of a package, by the type converted.
type errorForms struct {
	info        *types.Info
	conversions map[*types.TypeName][]errorConversion
	// order lists the converted types as first seen.
	order []*types.TypeName
}

func runPtrToError(pass *goanalysis.Pass) (any, error) {
	in, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, errNoInspector
	}
	forms := &errorForms{info: pass.TypesInfo, conversions: make(map[*types.TypeName][]errorConversion)}
	for _, f := range pass.Files {
		forms.walk(f, nil)
	}
	forms.instantiations()

	for _, name := range forms.order {
		reportMixedForms(pass, name, forms.conversions[name])
	}
	for c := range in.Root().Preorder((*ast.GenDecl)(nil)) {
		if decl, ok := c.Node().(*ast.GenDecl); ok && decl.Tok == token.TYPE {
			reportAmbiguousForms(pass, decl, forms.conversions)
		}
	}
	return nil, nil
}

// converted records that the value of type from at [pos, end) becomes a to.
func (f *errorForms) converted(to, from types.Type, n ast.Node) {
	if to == nil || from == nil || !isErrorInterface(to) {
		return
	}
	pointer := false
	t := types.Unalias(from)
	if p, ok := t.(*types.Pointer); ok {
		t, pointer = types.Unalias(p.Elem()), true
	}
	named, ok := t.(*types.Named)
	if !ok || types.IsInterface(named) {
		return
	}
	name := named.Origin().Obj()
	if _, ok := f.conversions[name]; !ok {
		f.order = append(f.order, name)
	}
	f.conversions[name] = append(f.conversions[name], errorConversion{pos: n.Pos(), end: n.End(), pointer: pointer})
}

// isErrorInterface reports whether t is an interface every value of which is
// an error.
func isErrorInterface(t types.Type) bool {
	if _, ok := types.Unalias(t).(*types.TypeParam); ok {
		return false
	}
	return types.IsInterface(t) && types.Implements(t, errorInterface)
}

// assigned records the conversions assigning values to targets of types to
// makes, including from a single multi-valued expression.
func (f *errorForms) assigned(to []types.Type, values []ast.Expr) {
	if len(values) == 1 && len(to) > 1 {
		if tuple, ok := f.info.TypeOf(values[0]).(*types.Tuple); ok {
			for i := range min(len(to), tuple.Len()) {
				f.converted(to[i], tuple.At(i).Type(), values[0])
			}
		}
		return
	}
	for i := range min(len(to), len(values)) {
		f.converted(to[i], f.info.TypeOf(values[i]), values[i])
	}
}

// walk records the conversions under n, inside a function of signature sig.
func (f *errorForms) walk(n ast.Node, sig *types.Signature) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if fn, ok := f.info.Defs[n.Name].(*types.Func); ok && n.Body != nil {
				f.walk(n.Body, fn.Signature())
			}
			return false
		case *ast.FuncLit:
			inner, _ := f.info.TypeOf(n).(*types.Signature)
			f.walk(n.Body, inner)
			return false
		case *ast.ReturnStmt:
			f.returned(sig, n)
		case ast.Stmt:
			f.statement(n)
		case ast.Expr:
			f.expression(n)
		case *ast.ValueSpec:
			if n.Type != nil {
				f.assigned(slices.Repeat([]types.Type{f.info.TypeOf(n.Type)}, len(n.Names)), n.Values)
			}
		}
		return true
	})
}

func (f *errorForms) returned(sig *types.Signature, ret *ast.ReturnStmt) {
	if sig == nil {
		return
	}
	var to []types.Type
	for v := range sig.Results().Variables() {
		to = append(to, v.Type())
	}
	f.assigned(to, ret.Results)
}

func (f *errorForms) statement(s ast.Stmt) {
	switch s := s.(type) {
	case *ast.AssignStmt:
		to := make([]types.Type, len(s.Lhs))
		for i, lhs := range s.Lhs {
			to[i] = f.info.TypeOf(lhs)
		}
		f.assigned(to, s.Rhs)
	case *ast.SendStmt:
		if ch, ok := coreChan(f.info.TypeOf(s.Chan)); ok {
			f.converted(ch.Elem(), f.info.TypeOf(s.Value), s.Value)
		}
	case *ast.RangeStmt:
		f.ranged(s)
	case *ast.TypeSwitchStmt:
		f.typeSwitched(s)
	}
}

func coreChan(t types.Type) (*types.Chan, bool) {
	if t == nil {
		return nil, false
	}
	ch, ok := t.Underlying().(*types.Chan)
	return ch, ok
}

// ranged records the conversions of a range statement assigning to variables
// declared before it.
func (f *errorForms) ranged(s *ast.RangeStmt) {
	if s.Tok != token.ASSIGN {
		return
	}
	var key, value types.Type
	switch x := f.info.TypeOf(s.X).Underlying().(type) {
	case *types.Slice:
		value = x.Elem()
	case *types.Array:
		value = x.Elem()
	case *types.Map:
		key, value = x.Key(), x.Elem()
	case *types.Chan:
		key = x.Elem()
	}
	if s.Key != nil {
		f.converted(f.info.TypeOf(s.Key), key, s.X)
	}
	if s.Value != nil {
		f.converted(f.info.TypeOf(s.Value), value, s.X)
	}
}

// typeSwitched records the cases of a switch on an error: each names a form
// of error.
func (f *errorForms) typeSwitched(s *ast.TypeSwitchStmt) {
	var operand ast.Expr
	ast.Inspect(s.Assign, func(n ast.Node) bool {
		if assert, ok := n.(*ast.TypeAssertExpr); ok {
			operand = assert.X
		}
		return operand == nil
	})
	if operand == nil {
		return
	}
	from := f.info.TypeOf(operand)
	for _, clause := range s.Body.List {
		if c, ok := clause.(*ast.CaseClause); ok {
			for _, t := range c.List {
				f.converted(from, f.info.TypeOf(t), t)
			}
		}
	}
}

func (f *errorForms) expression(e ast.Expr) {
	switch e := e.(type) {
	case *ast.CallExpr:
		f.called(e)
	case *ast.CompositeLit:
		f.composite(e)
	case *ast.TypeAssertExpr:
		if e.Type != nil {
			f.converted(f.info.TypeOf(e.X), f.info.TypeOf(e.Type), e.Type)
		}
	}
}

func (f *errorForms) called(call *ast.CallExpr) {
	fun := f.info.Types[call.Fun]
	if fun.IsType() {
		if len(call.Args) == 1 {
			f.converted(fun.Type, f.info.TypeOf(call.Args[0]), call.Args[0])
		}
		return
	}
	sig, ok := f.info.TypeOf(call.Fun).(*types.Signature)
	if !ok {
		return
	}
	// The arguments of a generic function are converted to its constraint
	// where it is instantiated, not to the parameters' types here.
	if f.generic(call.Fun) {
		return
	}
	var to []types.Type
	params := sig.Params()
	count := len(call.Args)
	if count == 1 {
		if tuple, ok := f.info.TypeOf(call.Args[0]).(*types.Tuple); ok {
			count = tuple.Len()
		}
	}
	for i := range count {
		switch {
		case sig.Variadic() && !call.Ellipsis.IsValid() && i >= params.Len()-1:
			if slice, ok := params.At(params.Len() - 1).Type().Underlying().(*types.Slice); ok {
				to = append(to, slice.Elem())
			}
		case i < params.Len():
			to = append(to, params.At(i).Type())
		}
	}
	f.assigned(to, call.Args)
}

// generic reports whether fun names a generic function being instantiated.
func (f *errorForms) generic(fun ast.Expr) bool {
	var id *ast.Ident
	switch x := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	case *ast.IndexExpr:
		return f.generic(x.X)
	case *ast.IndexListExpr:
		return f.generic(x.X)
	}
	if id == nil {
		return false
	}
	_, ok := f.info.Instances[id]
	return ok
}

func (f *errorForms) composite(lit *ast.CompositeLit) {
	t := f.info.TypeOf(lit)
	if t == nil {
		return
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for i, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok {
					if field := f.info.Uses[key]; field != nil {
						f.converted(field.Type(), f.info.TypeOf(kv.Value), kv.Value)
					}
				}
			} else if i < u.NumFields() {
				f.converted(u.Field(i).Type(), f.info.TypeOf(elt), elt)
			}
		}
	case *types.Slice:
		f.elements(lit, nil, u.Elem())
	case *types.Array:
		f.elements(lit, nil, u.Elem())
	case *types.Map:
		f.elements(lit, u.Key(), u.Elem())
	}
}

func (f *errorForms) elements(lit *ast.CompositeLit, key, value types.Type) {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			f.converted(key, f.info.TypeOf(kv.Key), kv.Key)
			elt = kv.Value
		}
		f.converted(value, f.info.TypeOf(elt), elt)
	}
}

// instantiations records the type arguments constrained to be errors.
func (f *errorForms) instantiations() {
	ids := make([]*ast.Ident, 0, len(f.info.Instances))
	for id := range f.info.Instances {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b *ast.Ident) int { return int(a.Pos() - b.Pos()) })
	for _, id := range ids {
		var params *types.TypeParamList
		switch obj := f.info.Uses[id].(type) {
		case *types.Func:
			params = obj.Signature().TypeParams()
		case *types.TypeName:
			if named, ok := types.Unalias(obj.Type()).(*types.Named); ok {
				params = named.TypeParams()
			}
		}
		args := f.info.Instances[id].TypeArgs
		for i := range min(params.Len(), args.Len()) {
			constraint, ok := params.At(i).Constraint().Underlying().(*types.Interface)
			if ok && types.Implements(constraint, errorInterface) {
				f.convertedToError(args.At(i), id)
			}
		}
	}
}

func (f *errorForms) convertedToError(from types.Type, n ast.Node) {
	f.converted(types.Universe.Lookup("error").Type(), from, n)
}

// reportMixedForms reports every conversion of a type converted both as a
// value and as a pointer.
func reportMixedForms(pass *goanalysis.Pass, name *types.TypeName, conversions []errorConversion) {
	slices.SortStableFunc(conversions, func(a, b errorConversion) int { return int(a.pos - b.pos) })
	first := make(map[bool]errorConversion, 2)
	for _, c := range conversions {
		if _, ok := first[c.pointer]; !ok {
			first[c.pointer] = c
		}
	}
	if len(first) < 2 {
		return
	}
	display := types.TypeString(name.Type(), types.RelativeTo(pass.Pkg))
	if named, ok := name.Type().(*types.Named); ok && named.TypeParams().Len() > 0 {
		display = name.Name()
	}
	forms := map[bool]string{false: "value", true: "pointer"}
	for _, c := range conversions {
		other := first[!c.pointer]
		pass.Report(goanalysis.Diagnostic{
			Pos:     c.pos,
			End:     c.end,
			Message: display + " is converted to error both as a value and as a pointer",
			Related: []goanalysis.RelatedInformation{{
				Pos:     other.pos,
				End:     other.end,
				Message: "converted as a " + forms[other.pointer] + " here",
			}},
		})
	}
}

// reportAmbiguousForms reports the types decl declares whose value and
// pointer both are errors while neither is ever used as one, so that callers
// cannot tell which to test for.
func reportAmbiguousForms(pass *goanalysis.Pass, decl *ast.GenDecl, converted map[*types.TypeName][]errorConversion) {
	for _, spec := range decl.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Assign.IsValid() {
			continue
		}
		name, ok := pass.TypesInfo.Defs[ts.Name].(*types.TypeName)
		if !ok || len(converted[name]) > 0 || types.IsInterface(name.Type()) || !types.Implements(name.Type(), errorInterface) {
			continue
		}
		diag := goanalysis.Diagnostic{
			Pos:     ts.Name.Pos(),
			End:     ts.Name.End(),
			Message: "both " + name.Name() + " and *" + name.Name() + " implement the error interface, making the intent ambiguous",
		}
		if ts.TypeParams == nil {
			diag.SuggestedFixes = declareForm(pass, decl, name.Name())
		}
		pass.Report(diag)
	}
}

// declareForm returns the fixes declaring, after decl, which form of name is
// the error.
func declareForm(pass *goanalysis.Pass, decl *ast.GenDecl, name string) []goanalysis.SuggestedFix {
	end := afterTrailingComment(pass, decl)
	fix := func(form, value string) goanalysis.SuggestedFix {
		return goanalysis.SuggestedFix{
			Message:   "Declare that " + form + " implements error",
			TextEdits: []goanalysis.TextEdit{{Pos: end, End: end, NewText: []byte("\n\nvar _ error = " + value)}},
		}
	}
	return []goanalysis.SuggestedFix{
		fix(name, "*new("+name+")"),
		fix("*"+name, "(*"+name+")(nil)"),
	}
}

// afterTrailingComment returns the end of decl, or of the comment following
// it on the same line.
func afterTrailingComment(pass *goanalysis.Pass, decl *ast.GenDecl) token.Pos {
	line := pass.Fset.Position(decl.End()).Line
	for _, f := range pass.Files {
		if decl.Pos() < f.FileStart || decl.Pos() > f.FileEnd {
			continue
		}
		for _, group := range f.Comments {
			if group.Pos() >= decl.End() && pass.Fset.Position(group.Pos()).Line == line {
				return group.End()
			}
		}
	}
	return decl.End()
}
