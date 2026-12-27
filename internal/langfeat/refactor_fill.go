package langfeat

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/typecheck"
)

// selected returns the nodes of type N enclosing the selection, innermost
// first, followed by those within it.
func selected[N ast.Node](c *actionContext) []N {
	var out []N
	for _, n := range c.path {
		if m, ok := n.(N); ok {
			out = append(out, m)
		}
	}
	if c.start == c.end || len(c.path) == 0 {
		return out
	}
	ast.Inspect(c.path[0], func(n ast.Node) bool {
		if n == nil || n.Pos() > c.end || n.End() < c.start {
			return false
		}
		if m, ok := n.(N); ok && n != c.path[0] {
			out = append(out, m)
		}
		return true
	})
	return out
}

// insertBeforeBrace returns the edit inserting lines, each already indented,
// ahead of the closing brace at rbrace, which belongs to a construct indented
// by indent.
func (c *actionContext) insertBeforeBrace(rbrace token.Pos, lines, indent string) Edit {
	offset := c.off(rbrace)
	lineStart := bytes.LastIndexByte(c.text[:offset], '\n') + 1
	if strings.TrimSpace(string(c.text[lineStart:offset])) == "" {
		return Edit{Range: Range{StartOffset: lineStart, EndOffset: offset}, NewText: lines + indent}
	}
	return Edit{Range: Range{StartOffset: offset, EndOffset: offset}, NewText: "\n" + lines + indent}
}

// fillStruct offers to set the missing fields of each struct literal at the
// selection.
func (c *actionContext) fillStruct() {
	for _, lit := range selected[*ast.CompositeLit](c) {
		typ, st, missing, ok := c.missingFields(lit)
		if !ok || len(missing) == 0 {
			continue
		}
		c.add(KindFillStruct, "Fill "+c.structName(typ, st), func(context.Context) ([]FileChange, error) {
			return c.applyFillStruct(lit, missing)
		})
	}
}

// missingFields returns the fields of lit's struct type that lit does not
// set and this package can set. ok is false unless lit is a keyed (or empty)
// struct literal.
func (c *actionContext) missingFields(lit *ast.CompositeLit) (typ types.Type, st *types.Struct, missing []*types.Var, ok bool) {
	typ = c.info.TypeOf(lit)
	if typ == nil || !lit.Lbrace.IsValid() || !lit.Rbrace.IsValid() {
		return nil, nil, nil, false
	}
	if ptr, isPtr := typ.Underlying().(*types.Pointer); isPtr {
		typ = ptr.Elem()
	}
	st, ok = typ.Underlying().(*types.Struct)
	if !ok {
		return nil, nil, nil, false
	}
	set, ok := keyedFields(lit, st)
	if !ok {
		return nil, nil, nil, false
	}
	for f := range st.Fields() {
		accessible := f.Exported() || f.Pkg() == c.pkg || f.Pkg() != nil && f.Pkg().Path() == c.pkg.Path()
		if f.Name() != "_" && accessible && !set[f.Name()] {
			missing = append(missing, f)
		}
	}
	return typ, st, missing, true
}

func hasField(st *types.Struct, name string) bool {
	for f := range st.Fields() {
		if f.Name() == name {
			return true
		}
	}
	return false
}

// keyedFields returns the fields lit sets by name; ok is false if it has an
// element without the name of a field as its key.
func keyedFields(lit *ast.CompositeLit, st *types.Struct) (set map[string]bool, ok bool) {
	set = map[string]bool{}
	for _, elt := range lit.Elts {
		kv, isKV := elt.(*ast.KeyValueExpr)
		if !isKV {
			return nil, false
		}
		key, isIdent := kv.Key.(*ast.Ident)
		if !isIdent || !hasField(st, key.Name) {
			return nil, false
		}
		set[key.Name] = true
	}
	return set, true
}

// structName names a struct type the way gopls titles it.
func (c *actionContext) structName(typ types.Type, st *types.Struct) string {
	if typ != types.Type(st) {
		return types.TypeString(typ, qualifier(c.pkg))
	}
	var b strings.Builder
	b.WriteString("anonymous struct{ ")
	n := 0
	for f := range st.Fields() {
		if b.Len() > 38 || n > 3 {
			b.WriteString("...")
			break
		}
		fmt.Fprintf(&b, "%s: %s; ", f.Name(), f.Type())
		n++
	}
	b.WriteString(" }")
	return b.String()
}

func (c *actionContext) applyFillStruct(lit *ast.CompositeLit, missing []*types.Var) ([]FileChange, error) {
	indent := c.lineIndent(lit.Lbrace)
	imports := c.imports()
	var fields []string
	for _, f := range missing {
		value, ok := c.fieldValue(imports, f, lit.Pos())
		if ok {
			fields = append(fields, f.Name()+": "+value)
		}
	}
	if len(fields) == 0 {
		return nil, unsafef("no field can be filled")
	}
	var lines strings.Builder
	for _, f := range fields {
		lines.WriteString(indent + "\t" + f + ",\n")
	}

	var edits []Edit
	switch {
	case len(lit.Elts) == 0:
		body := c.slice(lit.Lbrace+1, lit.Rbrace)
		if strings.TrimSpace(body) == "" {
			edits = append(edits, c.edit(lit.Lbrace+1, lit.Rbrace, "\n"+lines.String()+indent))
		} else {
			edits = append(edits, c.insertBeforeBrace(lit.Rbrace, lines.String(), indent))
		}
	case c.tf.Line(lit.Lbrace) == c.tf.Line(lit.Rbrace):
		var all strings.Builder
		all.WriteString("\n")
		for _, elt := range lit.Elts {
			all.WriteString(indent + "\t" + c.src(elt) + ",\n")
		}
		all.WriteString(lines.String() + indent)
		edits = append(edits, c.edit(lit.Lbrace+1, lit.Rbrace, all.String()))
	default:
		last := lit.Elts[len(lit.Elts)-1]
		if !containsComma(c.slice(last.End(), lit.Rbrace)) {
			edits = append(edits, c.edit(last.End(), last.End(), ","))
		}
		edits = append(edits, c.insertBeforeBrace(lit.Rbrace, lines.String(), indent))
	}
	return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
}

// containsComma reports whether src holds a comma token.
func containsComma(src string) bool {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", -1, len(src)), []byte(src), nil, 0)
	for {
		switch _, tok, _ := s.Scan(); tok {
		case token.COMMA:
			return true
		case token.EOF:
			return false
		}
	}
}

// fieldValue picks the value filled into f: a variable in scope named like
// the field and of its type, or else an empty value of that type.
func (c *actionContext) fieldValue(imports *importSet, f *types.Var, pos token.Pos) (string, bool) {
	scope := c.scopeAt(pos)
	for s := scope; s != nil && s != types.Universe; s = s.Parent() {
		for _, name := range s.Names() {
			v, ok := c.lookup(name, pos).(*types.Var)
			if ok && strings.EqualFold(name, f.Name()) && types.Identical(v.Type(), f.Type()) && !c.declaring(v, pos) {
				return name, true
			}
		}
	}
	value, err := c.emptyValue(imports, f.Type())
	return value, err == nil
}

// declaring reports whether v is being declared by the statement around pos,
// whose initializer cannot refer to it.
func (c *actionContext) declaring(v *types.Var, pos token.Pos) bool {
	for _, n := range c.path {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Pos() <= v.Pos() && v.Pos() < n.End() && n.Pos() <= pos && pos < n.End() {
				return true
			}
		case *ast.ValueSpec:
			if n.Pos() <= v.Pos() && v.Pos() < n.End() && n.Pos() <= pos && pos < n.End() {
				return true
			}
		}
	}
	return false
}

// emptyValue spells a usable empty value of t: unlike zeroValue, containers,
// channels, functions and pointers are allocated rather than left nil.
func (c *actionContext) emptyValue(imports *importSet, t types.Type) (string, error) {
	compose := func(format string, t types.Type) (string, error) {
		name, err := imports.typeString(t)
		return fmt.Sprintf(format, name), err
	}
	switch u := t.(type) {
	case *types.Slice, *types.Map, *types.Array:
		return compose("%s{}", t)
	case *types.Chan:
		ch := types.NewChan(types.SendRecv, u.Elem())
		return compose("make(%s)", ch)
	case *types.Signature:
		lit, err := compose("%s", t)
		return lit + ` { panic("TODO") }`, err
	case *types.Pointer:
		switch elem := types.Unalias(u.Elem()); elem.Underlying().(type) {
		case *types.Struct, *types.Array, *types.Slice, *types.Map:
			return compose("&%s{}", u.Elem())
		case *types.Interface:
			return identNil, nil
		}
		return compose("new(%s)", u.Elem())
	case *types.Named, *types.Alias:
		switch t.Underlying().(type) {
		case *types.Slice, *types.Map:
			return compose("%s{}", t)
		}
	}
	return imports.zeroValue(t)
}

// fillSwitch offers to add the missing cases of each switch at the
// selection.
func (c *actionContext) fillSwitch() {
	for _, n := range selected[ast.Stmt](c) {
		var (
			named   *types.Named
			body    *ast.BlockStmt
			cases   func(*importSet) []string
			operand ast.Expr
		)
		switch stmt := n.(type) {
		case *ast.TypeSwitchStmt:
			named, operand = c.typeSwitchOperand(stmt)
			body = stmt.Body
			cases = func(imports *importSet) []string { return c.missingTypeCases(imports, named, body) }
		case *ast.SwitchStmt:
			if stmt.Tag == nil {
				continue
			}
			named, _ = types.Unalias(c.info.TypeOf(stmt.Tag)).(*types.Named)
			body, operand = stmt.Body, stmt.Tag
			cases = func(imports *importSet) []string { return c.missingConstCases(imports, named, body) }
		default:
			continue
		}
		if named == nil || named.Obj().Pkg() == nil || !body.Lbrace.IsValid() || !body.Rbrace.IsValid() || hasDefault(body) {
			continue
		}
		if len(cases(c.imports())) == 0 {
			continue
		}
		title := "Add cases for " + types.TypeString(named, qualifier(c.pkg))
		c.add(KindFillSwitch, title, func(context.Context) ([]FileChange, error) {
			return c.applyFillSwitch(n, named, operand, body, cases)
		})
	}
}

// typeSwitchOperand returns the interface a type switch discriminates and
// the expression its default case can report.
func (c *actionContext) typeSwitchOperand(stmt *ast.TypeSwitchStmt) (*types.Named, ast.Expr) {
	var assert ast.Expr
	var report ast.Expr
	switch assign := stmt.Assign.(type) {
	case *ast.ExprStmt:
		assert = assign.X
	case *ast.AssignStmt:
		assert, report = assign.Rhs[0], assign.Lhs[0]
	}
	ta, ok := assert.(*ast.TypeAssertExpr)
	if !ok {
		return nil, nil
	}
	if report == nil {
		report = ta.X
	}
	named, ok := types.Unalias(c.info.TypeOf(ta.X)).(*types.Named)
	if !ok || !types.IsInterface(named) {
		return nil, nil
	}
	return named, report
}

func hasDefault(body *ast.BlockStmt) bool {
	return slices.ContainsFunc(body.List, func(s ast.Stmt) bool {
		clause, ok := s.(*ast.CaseClause)
		return ok && len(clause.List) == 0
	})
}

func caseExprs(body *ast.BlockStmt) []ast.Expr {
	var out []ast.Expr
	for _, s := range body.List {
		if clause, ok := s.(*ast.CaseClause); ok {
			out = append(out, clause.List...)
		}
	}
	return out
}

// packageObjects returns pkg's package-level objects in name order. pkg may be
// one the check did not import itself, and still being filled.
func packageObjects(pkg *types.Package) []types.Object {
	var out []types.Object
	typecheck.ReadScopes(func() {
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			out = append(out, scope.Lookup(name))
		}
	})
	return out
}

// missingTypeCases spells each concrete type of the interface's package that
// implements it and has no case yet.
func (c *actionContext) missingTypeCases(imports *importSet, iface *types.Named, body *ast.BlockStmt) []string {
	var existing []types.Type
	for _, e := range caseExprs(body) {
		if tv, ok := c.info.Types[e]; ok && tv.IsType() {
			existing = append(existing, tv.Type)
		}
	}
	var out []string
	for _, obj := range packageObjects(c.cp.Complete(iface.Obj().Pkg())) {
		obj, ok := obj.(*types.TypeName)
		if !ok || obj.IsAlias() {
			continue
		}
		named, ok := obj.Type().(*types.Named)
		if !ok || types.IsInterface(named) || named.TypeParams().Len() > 0 {
			continue
		}
		var t types.Type = named
		if !types.AssignableTo(t, iface) {
			t = types.NewPointer(named)
			if !types.AssignableTo(t, iface) {
				continue
			}
		}
		if slices.ContainsFunc(existing, func(e types.Type) bool { return types.Identical(e, t) }) {
			continue
		}
		if text, err := imports.typeString(t); err == nil {
			out = append(out, text)
		}
	}
	return out
}

// missingConstCases spells one constant for each value of the named type
// that has no case yet.
func (c *actionContext) missingConstCases(imports *importSet, named *types.Named, body *ast.BlockStmt) []string {
	if named == nil || named.Obj().Pkg() == nil {
		return nil
	}
	covered := map[string]bool{}
	for _, e := range caseExprs(body) {
		if v := c.info.Types[e].Value; v != nil {
			covered[v.ExactString()] = true
		}
	}
	var found []*types.Const
	for _, obj := range packageObjects(c.cp.Complete(named.Obj().Pkg())) {
		k, ok := obj.(*types.Const)
		if ok && k.Name() != "_" && (k.Exported() || k.Pkg().Path() == c.pkg.Path()) && types.Identical(k.Type(), named) {
			found = append(found, k)
		}
	}
	var out []string
	for _, k := range found {
		if covered[k.Val().ExactString()] {
			continue
		}
		covered[k.Val().ExactString()] = true
		if q := imports.qualify(k.Pkg()); q != "" {
			out = append(out, q+"."+k.Name())
		} else {
			out = append(out, k.Name())
		}
	}
	return out
}

func (c *actionContext) applyFillSwitch(stmt ast.Stmt, named *types.Named, operand ast.Expr, body *ast.BlockStmt, cases func(*importSet) []string) ([]FileChange, error) {
	indent := c.lineIndent(stmt.Pos())
	imports := c.imports()
	var b strings.Builder
	for _, text := range cases(imports) {
		b.WriteString(indent + "case " + text + ":\n")
	}
	typeName := named.Obj().Pkg().Name() + "." + named.Obj().Name()
	b.WriteString(indent + "default:\n")
	if isDottedPath(operand) {
		// Re-evaluating a selector chain has no side effects.
		fmtName := imports.local("fmt", "fmt")
		if fmtName != "" {
			fmtName += "."
		}
		fmt.Fprintf(&b, "%s\tpanic(%sSprintf(%q, %s))\n", indent, fmtName, "unexpected "+typeName+": %#v", c.src(operand))
	} else {
		fmt.Fprintf(&b, "%s\tpanic(%q)\n", indent, "unexpected "+typeName)
	}
	edits := []Edit{c.insertBeforeBrace(body.Rbrace, b.String(), indent)}
	return c.change(append(edits, imports.edits(c.tf, c.text)...)...)
}

// isDottedPath reports whether e is an identifier or a chain of field
// selections from one.
func isDottedPath(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name != "_"
	case *ast.SelectorExpr:
		return isDottedPath(e.X)
	}
	return false
}
