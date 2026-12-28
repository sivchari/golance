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
	"golang.org/x/tools/go/types/typeutil"

	"github.com/sivchari/golance/internal/check"
)

// inlineCall offers to replace the call at the cursor with the body of the
// function it calls. The inlining is planned before it is offered, so that
// an offered action works.
func (c *actionContext) inlineCall() {
	if c.q.Automatic && c.start == c.end {
		return
	}
	call, fn, ok := c.staticCall()
	if !ok {
		return
	}
	cp, ok := c.calleePackage(fn)
	var dep *Dependency
	if !ok {
		if dep, ok = c.dependencyCallee(fn); !ok || !c.admits(dep, fn) {
			return
		}
		cp = dep.Package
	}
	in, err := c.planInline(cp, dep, call, fn)
	if err != nil {
		return
	}
	edits, err := c.inlineEdits(call, in)
	if err != nil {
		return
	}
	if out, err := splice(c.text, edits); err != nil || hasSyntaxErrors(c.q.File, out) {
		return
	}
	if dep != nil && !c.stillCompiles(edits) {
		return
	}
	c.add(KindInlineCall, "Inline call to "+fn.Name(), func(context.Context) ([]FileChange, error) { return c.change(edits...) })
}

// calleePackage returns the checked package declaring fn, if it is the
// queried one or another of the workspace.
func (c *actionContext) calleePackage(fn *types.Func) (*check.CheckedPackage, bool) {
	if fn.Pkg() == c.pkg {
		return c.cp, true
	}
	ws := c.q.Workspace
	if ws == nil || !ws.Contains(fn.Pkg().Path()) {
		return nil, false
	}
	cp, err := ws.Package(c.context(), fn.Pkg().Path())
	return cp, err == nil
}

// staticCall returns the innermost call around the selection whose opening
// parenthesis is on the selection's line, and the function it calls.
func (c *actionContext) staticCall() (*ast.CallExpr, *types.Func, bool) {
	for _, n := range c.path {
		switch n := n.(type) {
		case *ast.FuncLit:
			return nil, nil, false
		case *ast.CallExpr:
			fn := typeutil.StaticCallee(c.info, n)
			if fn == nil || fn.Pkg() == nil || c.tf.Line(n.Lparen) != c.tf.Line(c.start) {
				return nil, nil, false
			}
			sig := fn.Signature()
			if fn.Origin() != fn || sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
				return nil, nil, false
			}
			return n, fn, true
		}
	}
	return nil, nil, false
}

// inlined is the text replacing a call, or with statement set, replacing the
// whole statement making it.
type inlined struct {
	text      string
	statement ast.Stmt
	imports   *importSet
}

// inlineEdits returns the edits to the queried file that put in in place of
// call.
func (c *actionContext) inlineEdits(call *ast.CallExpr, in *inlined) ([]Edit, error) {
	from, to := call.Pos(), call.End()
	if in.statement != nil {
		from, to = in.statement.Pos(), in.statement.End()
	}
	edits := []Edit{c.edit(from, to, in.text)}
	edits = append(edits, orphanedImports(c.info, c.file, c.tf, c.text, edits)...)
	return in.imports.apply(c.q.File, c.text, c.q.Local, edits)
}

// inliner carries what is needed to move one function body to a call site.
type inliner struct {
	c    *actionContext
	call *ast.CallExpr
	// dep is the callee's package if it is outside the workspace.
	dep *Dependency
	// info, file, tf and text describe the callee's file; fn is the callee
	// as its own package sees it.
	info *types.Info
	fset *token.FileSet
	pkg  *types.Package
	file *ast.File
	tf   *token.File
	text []byte
	decl *ast.FuncDecl
	fn   *types.Func

	imports *importSet
	// renames are the edits to the callee's source that make its names mean
	// the same at the call site.
	renames []Edit
	args    []inlineArg
}

// inlineArg pairs one parameter, or the receiver, with what the call passes
// for it.
type inlineArg struct {
	name  *ast.Ident // nil if unnamed
	typ   ast.Expr
	obj   *types.Var // nil if unnamed or blank
	value ast.Expr   // nil for a variadic or forwarded parameter
	// prefix is "&" or "*" when the receiver needs one.
	prefix string
}

// declarationOf finds fn's declaration in cp, matching by name and receiver
// since cp may have its own objects for them.
func declarationOf(cp *check.CheckedPackage, fn *types.Func) (*ast.File, *ast.FuncDecl) {
	for _, file := range cp.Files() {
		for _, d := range file.Decls {
			decl, ok := d.(*ast.FuncDecl)
			if !ok || decl.Name.Name != fn.Name() {
				continue
			}
			obj, ok := cp.Info().Defs[decl.Name].(*types.Func)
			if ok && recvTypeName(obj) == recvTypeName(fn) {
				return file, decl
			}
		}
	}
	return nil, nil
}

func recvTypeName(fn *types.Func) string {
	recv := fn.Signature().Recv()
	if recv == nil {
		return ""
	}
	t := recv.Type()
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return t.String()
}

func (c *actionContext) planInline(cp *check.CheckedPackage, dep *Dependency, call *ast.CallExpr, fn *types.Func) (*inlined, error) {
	in, err := c.loadCallee(cp, fn)
	if err != nil {
		return nil, err
	}
	in.call, in.dep = call, dep
	if err := in.resolveNames(); err != nil {
		return nil, err
	}
	if err := in.bindArguments(); err != nil {
		return nil, err
	}
	out, ok := in.asExpression()
	if !ok {
		out, ok = in.asStatements()
	}
	if !ok {
		out = in.asLiteral()
	}
	// Names were resolved for the whole declaration, of which the text may
	// hold only part.
	out.imports = out.imports.usedBy(out.text)
	return out, nil
}

// loadCallee finds the source of fn in cp.
func (c *actionContext) loadCallee(cp *check.CheckedPackage, fn *types.Func) (*inliner, error) {
	file, decl := declarationOf(cp, fn)
	if decl == nil || decl.Body == nil {
		return nil, unsafef("no source for %s", fn.Name())
	}
	tf := cp.FileSet().File(file.Pos())
	text, ok := cp.FileText(tf.Name())
	if !ok || hasSyntaxErrors(tf.Name(), text) {
		return nil, unsafef("cannot read the source of %s", fn.Name())
	}
	if decl.Doc != nil && slices.ContainsFunc(decl.Doc.List, func(x *ast.Comment) bool { return strings.HasPrefix(x.Text, "//go:") }) {
		return nil, unsafef("%s carries a compiler directive", fn.Name())
	}
	calleeFn, ok := cp.Info().Defs[decl.Name].(*types.Func)
	if !ok || hasErrorsWithin(cp, tf, decl) {
		return nil, unsafef("%s does not type-check", fn.Name())
	}
	return &inliner{
		c: c, info: cp.Info(), fset: cp.FileSet(), pkg: cp.Package(), file: file, tf: tf, text: text,
		decl: decl, fn: calleeFn, imports: c.imports(),
	}, nil
}

// hasErrorsWithin reports whether a compile error starts inside n.
func hasErrorsWithin(cp *check.CheckedPackage, tf *token.File, n ast.Node) bool {
	first, last := uint32(tf.Line(n.Pos())-1), uint32(tf.Line(n.End())-1) //nolint:gosec // a line number of a parsed file is small and positive
	return slices.ContainsFunc(compileErrors(cp), func(d check.Diag) bool {
		return d.File == tf.Name() && first <= d.StartLine && d.StartLine <= last
	})
}

// samePackage reports whether callee and caller share a package.
func (in *inliner) samePackage() bool { return in.pkg == in.c.pkg }

// resolveNames checks that every name the declaration refers to from outside
// itself can be referred to at the call site, recording the qualifications
// and renamings that takes.
func (in *inliner) resolveNames() error {
	var err error
	selected := map[*ast.Ident]bool{}
	ast.Inspect(in.decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			selected[n.Sel] = true
			if sel, ok := in.info.Selections[n]; ok && !in.samePackage() && !sel.Obj().Exported() {
				err = unsafef("%s uses the unexported %s", in.fn.Name(), n.Sel.Name)
			}
		case *ast.CompositeLit:
			if !in.samePackage() && !in.literalAccessible(n) {
				err = unsafef("%s builds a value with unexported fields", in.fn.Name())
			}
		}
		return true
	})
	ast.Inspect(in.decl, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || selected[id] || err != nil {
			return true
		}
		if e := in.resolveName(id); e != nil {
			err = e
		}
		return true
	})
	return err
}

func (in *inliner) literalAccessible(lit *ast.CompositeLit) bool {
	t := in.info.TypeOf(lit)
	if t == nil {
		return false
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return true
	}
	keyed := map[string]bool{}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			keyed = nil
			break
		}
		if id, ok := kv.Key.(*ast.Ident); ok {
			keyed[id.Name] = true
		}
	}
	for f := range st.Fields() {
		if !f.Exported() && (keyed == nil && len(lit.Elts) > 0 || keyed[f.Name()]) {
			return false
		}
	}
	return true
}

func (in *inliner) resolveName(id *ast.Ident) error {
	obj := in.info.Uses[id]
	if obj == nil || in.decl.Pos() <= obj.Pos() && obj.Pos() < in.decl.End() && obj.Pkg() == in.pkg {
		return nil
	}
	if v, ok := obj.(*types.Var); ok && v.IsField() {
		return nil
	}
	if pn, ok := obj.(*types.PkgName); ok {
		return in.qualify(id, pn.Imported().Path(), pn.Imported().Name(), false)
	}
	switch {
	case obj.Parent() == types.Universe:
		return in.sameAtCall(id, obj)
	case obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope():
		return nil
	case obj.Pkg() != in.pkg:
		return unsafef("%s relies on a dot import", in.fn.Name())
	case in.samePackage():
		return in.sameAtCall(id, obj)
	case !obj.Exported():
		return unsafef("%s uses the unexported %s", in.fn.Name(), id.Name)
	}
	return in.qualify(id, in.pkg.Path(), in.pkg.Name(), true)
}

// sameAtCall fails if id's name means something other than obj at the call.
func (in *inliner) sameAtCall(id *ast.Ident, obj types.Object) error {
	if in.c.lookup(id.Name, in.call.Pos()) != obj {
		return unsafef("%s is shadowed at the call", id.Name)
	}
	return nil
}

// qualify makes id, which names the package at path or with member set one
// of its members, refer to it from the call site.
func (in *inliner) qualify(id *ast.Ident, path, pkgName string, member bool) error {
	c := in.c
	if !importable(c.pkg.Path(), path) || in.dep != nil && !in.dep.copyable(path) {
		return unsafef("%s cannot be imported here", path)
	}
	name := in.imports.local(path, pkgName)
	if name == "" {
		return nil
	}
	if at := c.lookup(name, in.call.Pos()); at != nil {
		if pn, ok := at.(*types.PkgName); !ok || pn.Imported().Path() != path {
			return unsafef("%s is shadowed at the call", name)
		}
	}
	text := name
	if member {
		text = name + "." + id.Name
	}
	if text == id.Name {
		return nil
	}
	if namesIn(in.decl)[name] {
		return unsafef("%s already uses the name %s", in.fn.Name(), name)
	}
	from, to := in.tf.Offset(id.Pos()), in.tf.Offset(id.End())
	in.renames = append(in.renames, Edit{Range: Range{StartOffset: from, EndOffset: to}, NewText: text})
	return nil
}

func isPackageName(obj types.Object) bool {
	_, ok := obj.(*types.PkgName)
	return ok
}

// source returns the callee's source for n, renamed for the call site.
func (in *inliner) source(n ast.Node) string {
	from, to := in.tf.Offset(n.Pos()), in.tf.Offset(n.End())
	var edits []Edit
	for _, e := range in.renames {
		if e.Range.StartOffset >= from && e.Range.EndOffset <= to {
			e.Range.StartOffset -= from
			e.Range.EndOffset -= from
			edits = append(edits, e)
		}
	}
	out, err := splice(in.text[from:to], edits)
	if err != nil {
		return string(in.text[from:to])
	}
	return string(out)
}

// bindArguments pairs the receiver and parameters with the call's operands.
func (in *inliner) bindArguments() error {
	sig := in.fn.Signature()
	args := in.call.Args
	if in.decl.Recv != nil {
		var err error
		if args, err = in.bindReceiver(); err != nil {
			return err
		}
	}
	forwarded := false
	if len(args) == 1 {
		_, forwarded = in.c.info.TypeOf(args[0]).(*types.Tuple)
	}
	next, total := 0, sig.Params().Len()
	for _, field := range in.decl.Type.Params.List {
		in.bind(field, func() ast.Expr {
			i := next
			next++
			if forwarded || sig.Variadic() && i == total-1 || i >= len(args) {
				return nil
			}
			return args[i]
		})
	}
	return nil
}

// bind records the names field declares, each taking its value from value.
func (in *inliner) bind(field *ast.Field, value func() ast.Expr) {
	for i := range max(len(field.Names), 1) {
		arg := inlineArg{typ: field.Type, value: value()}
		if len(field.Names) > 0 {
			arg.name = field.Names[i]
			if arg.name.Name != "_" {
				arg.obj, _ = in.info.Defs[arg.name].(*types.Var)
			}
		}
		in.args = append(in.args, arg)
	}
}

// bindReceiver binds the receiver of a method call and returns the arguments
// left for the parameters.
func (in *inliner) bindReceiver() (args []ast.Expr, err error) {
	args = in.call.Args
	sel, ok := ast.Unparen(in.call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil, unsafef("unsupported method call")
	}
	selection, ok := in.c.info.Selections[sel]
	if !ok || len(selection.Index()) != 1 {
		return nil, unsafef("the method is promoted through an embedded field")
	}
	receiver, prefix := sel.X, ""
	switch {
	case selection.Kind() == types.MethodExpr && len(args) > 0:
		receiver, args = args[0], args[1:]
	case selection.Kind() == types.MethodVal:
		have := isPointer(in.c.info.TypeOf(sel.X))
		want := isPointer(in.fn.Signature().Recv().Type())
		switch {
		case want && !have:
			prefix = "&"
		case have && !want:
			prefix = "*"
		}
	default:
		return nil, unsafef("unsupported method call")
	}
	in.bind(in.decl.Recv.List[0], func() ast.Expr { return receiver })
	in.args[0].prefix = prefix
	if len(args) == 1 {
		if _, ok := in.c.info.TypeOf(args[0]).(*types.Tuple); ok {
			return nil, unsafef("a receiver cannot be mixed with forwarded results")
		}
	}
	return args, nil
}

// substitution is the argument standing for each parameter.
type substitution map[*types.Var]ast.Expr

// substitute decides whether every parameter can be replaced by its argument
// throughout body without changing what it computes.
func (in *inliner) substitute(body ast.Node) (substitution, bool) {
	if in.fn.Signature().Variadic() {
		return nil, false
	}
	facts := in.inspectBody(body)
	out := substitution{}
	for _, a := range in.args {
		if a.value == nil {
			return nil, false
		}
		uses, captured := in.usesOf(body, a.obj)
		if len(uses) == 0 {
			if !in.c.droppable(a.value) {
				return nil, false
			}
			continue
		}
		if captured || facts.written[a.obj] || !in.replaces(a, uses, body, facts) {
			return nil, false
		}
		out[a.obj] = a.value
	}
	return out, true
}

// calleeFacts is what matters about a callee's body for substitution.
type calleeFacts struct {
	written  map[*types.Var]bool
	declared map[string]bool
	calls    bool
}

func (in *inliner) inspectBody(body ast.Node) calleeFacts {
	facts := calleeFacts{written: map[*types.Var]bool{}, declared: map[string]bool{}}
	note := func(v *types.Var, _ token.Pos) { facts.written[v] = true }
	mutations(in.info, body, note, note)
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			tv := in.info.Types[n.Fun]
			facts.calls = facts.calls || !tv.IsType() && !tv.IsBuiltin()
		case *ast.Ident:
			if in.info.Defs[n] != nil {
				facts.declared[n.Name] = true
			}
		}
		return true
	})
	return facts
}

// usesOf returns the mentions of obj in body, and whether a function literal
// holds one.
func (in *inliner) usesOf(body ast.Node, obj *types.Var) (uses []*ast.Ident, captured bool) {
	if obj == nil {
		return nil, false
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			captured = captured || usesObject(in.info, n, obj)
		case *ast.Ident:
			if in.info.Uses[n] == obj {
				uses = append(uses, n)
			}
		}
		return true
	})
	return uses, captured
}

// droppable reports whether an argument nothing reads can be left out.
func (c *actionContext) droppable(e ast.Expr) bool {
	return c.sideEffectFree(e) && !c.lastUseOfLocal(e) && !c.usesImport(e)
}

// replaces reports whether the argument of a may stand for its parameter at
// each of uses.
func (in *inliner) replaces(a inlineArg, uses []*ast.Ident, body ast.Node, facts calleeFacts) bool {
	c := in.c
	constant := c.info.Types[a.value].Value != nil
	switch {
	case constant:
		// An untyped constant takes its type from its context, so the
		// parameter's must be the one it would default to.
		if a.prefix != "" || !in.defaultTypeOf(a.value, a.obj.Type()) {
			return false
		}
	case !c.sideEffectFree(a.value) || !c.stable(a.value) || facts.calls && !c.localOnly(a.value):
		return false
	case !sameType(c.info.TypeOf(a.value), a.obj.Type(), a.prefix):
		return false
	case !isName(a.value) && (len(uses) > 1 || inLoop(body, uses[0])):
		// Evaluating it again may build another value.
		return false
	}
	for name := range namesIn(a.value) {
		if facts.declared[name] {
			return false
		}
	}
	return a.prefix == "" || onlySelected(body, uses)
}

// inLoop reports whether a loop of body evaluates id repeatedly.
func inLoop(body ast.Node, id *ast.Ident) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ForStmt:
			found = found || n.Cond != nil && contains(n.Cond, id) || n.Post != nil && contains(n.Post, id) || contains(n.Body, id)
		case *ast.RangeStmt:
			found = found || contains(n.Body, id)
		}
		return !found
	})
	return found
}

func contains(n, inner ast.Node) bool { return n.Pos() <= inner.Pos() && inner.End() <= n.End() }

// isName reports whether e is an identifier or a selector, which may be
// repeated without being worth a variable.
func isName(e ast.Expr) bool {
	switch ast.Unparen(e).(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return true
	}
	return false
}

// defaultTypeOf reports whether the constant e, written at any place, would
// have type t there for lack of other context.
func (in *inliner) defaultTypeOf(e ast.Expr, t types.Type) bool {
	tv, err := types.Eval(in.c.fset, in.c.pkg, in.call.Pos(), in.c.src(e))
	return err == nil && types.Identical(types.Default(tv.Type), t)
}

func sameType(value, param types.Type, prefix string) bool {
	if value == nil {
		return false
	}
	switch prefix {
	case "&":
		value = types.NewPointer(value)
	case "*":
		ptr, ok := value.Underlying().(*types.Pointer)
		if !ok {
			return false
		}
		value = ptr.Elem()
	}
	// The two may come from different checks of the same package.
	return types.TypeString(value, nil) == types.TypeString(param, nil)
}

// onlySelected reports whether every use is the operand of a selector, which
// takes the address or dereferences as needed.
func onlySelected(body ast.Node, uses []*ast.Ident) bool {
	selected := map[ast.Expr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			selected[sel.X] = true
		}
		return true
	})
	return !slices.ContainsFunc(uses, func(id *ast.Ident) bool { return !selected[id] })
}

// usesImport reports whether e refers to an imported package.
func (c *actionContext) usesImport(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && isPackageName(c.info.Uses[id]) {
			found = true
		}
		return !found
	})
	return found
}

// substituted returns the callee's source for n with the parameters replaced.
func (in *inliner) substituted(n ast.Node, with substitution) []Edit {
	var edits []Edit
	var stack []ast.Node
	ast.Inspect(n, func(m ast.Node) bool {
		if m == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if id, ok := m.(*ast.Ident); ok {
			if value, ok := in.replacement(id, with); ok {
				var parent ast.Node
				if len(stack) > 0 {
					parent = stack[len(stack)-1]
				}
				from, to := in.tf.Offset(id.Pos()), in.tf.Offset(id.End())
				text := parenthesize(parent, id, value, in.c.src(value))
				edits = append(edits, Edit{Range: Range{StartOffset: from, EndOffset: to}, NewText: text})
			}
		}
		stack = append(stack, m)
		return true
	})
	return edits
}

// replacement returns the argument id stands for, if it names a parameter.
func (in *inliner) replacement(id *ast.Ident, with substitution) (ast.Expr, bool) {
	v, ok := in.info.Uses[id].(*types.Var)
	if !ok {
		return nil, false
	}
	value, ok := with[v]
	return value, ok
}

// spliced returns the callee's source for n, renamed and substituted.
func (in *inliner) spliced(n ast.Node, with substitution) string {
	saved := in.renames
	in.renames = slices.Concat(saved, in.substituted(n, with))
	defer func() { in.renames = saved }()
	return in.source(n)
}

// hasControl reports whether body has statements whose meaning depends on
// being inside their own function.
func hasControl(info *types.Info, body ast.Node, returns bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.DeferStmt, *ast.LabeledStmt:
			found = true
		case *ast.ReturnStmt:
			found = found || returns
		case *ast.FuncLit:
			found = found || !returns
		case *ast.Ident:
			if n.Name == builtinRecover && info.Uses[n] == types.Universe.Lookup(builtinRecover) {
				found = true
			}
		}
		return !found
	})
	return found
}

// asExpression replaces the call by the expression a single-return function
// returns.
func (in *inliner) asExpression() (*inlined, bool) {
	c := in.c
	if len(in.decl.Body.List) != 1 || in.fn.Signature().Results().Len() != 1 {
		return nil, false
	}
	ret, ok := in.decl.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 || hasControl(in.info, ret.Results[0], false) {
		return nil, false
	}
	result := ret.Results[0]
	with, ok := in.substitute(result)
	if !ok {
		return nil, false
	}
	text := in.spliced(result, with)

	if !in.keepsType(result, text, with) {
		return nil, false
	}
	switch parent := c.parentOf(in.call).(type) {
	case *ast.ExprStmt:
		call, isCall := ast.Unparen(result).(*ast.CallExpr)
		if !isCall || in.info.Types[call.Fun].IsType() || in.info.Types[call.Fun].IsBuiltin() {
			return nil, false
		}
	case *ast.GoStmt, *ast.DeferStmt:
		return nil, false
	default:
		text = parenthesize(parent, in.call, result, text)
	}
	return &inlined{text: text, imports: in.imports}, true
}

// keepsType reports whether text, the callee's result expression moved to the
// call, has the type the call had.
func (in *inliner) keepsType(result ast.Expr, text string, with substitution) bool {
	c := in.c
	if len(in.imports.added) == 0 {
		// Every name resolves at the call, so check the text there.
		tv, err := types.Eval(c.fset, c.pkg, in.call.Pos(), text)
		want := c.info.TypeOf(in.call)
		if err != nil || want == nil || types.TypeString(types.Default(tv.Type), nil) != types.TypeString(want, nil) {
			return false
		}
	} else if !in.constantsOnlyPassedOn(result, with) {
		return false
	}
	// Out of the return statement, nothing converts the expression to the
	// declared result type.
	tv, err := types.Eval(in.fset, in.pkg, result.Pos(), string(in.text[in.tf.Offset(result.Pos()):in.tf.Offset(result.End())]))
	declared := in.fn.Signature().Results().At(0).Type()
	return err == nil && types.Identical(types.Default(tv.Type), declared)
}

// constantsOnlyPassedOn reports whether every parameter replaced by a
// constant is only handed to another function, so that no operation on it is
// evaluated at compile time.
func (in *inliner) constantsOnlyPassedOn(result ast.Expr, with substitution) bool {
	constant := map[*types.Var]bool{}
	for _, a := range in.args {
		if _, ok := with[a.obj]; ok && a.value != nil && in.c.info.Types[a.value].Value != nil {
			constant[a.obj] = true
		}
	}
	passed := map[ast.Expr]bool{}
	ast.Inspect(result, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if tv := in.info.Types[call.Fun]; !tv.IsType() && !tv.IsBuiltin() {
				for _, arg := range call.Args {
					passed[arg] = true
				}
			}
		}
		return true
	})
	ok := true
	ast.Inspect(result, func(n ast.Node) bool {
		if id, isIdent := n.(*ast.Ident); isIdent {
			if v, isVar := in.info.Uses[id].(*types.Var); isVar && constant[v] && !passed[id] {
				ok = false
			}
		}
		return ok
	})
	return ok
}

// parenthesize wraps text, standing for e, if replacing old under parent
// would otherwise change how it parses.
func parenthesize(parent ast.Node, old, e ast.Expr, text string) string {
	switch ast.Unparen(e).(type) {
	case *ast.BinaryExpr, *ast.UnaryExpr, *ast.StarExpr:
	default:
		return text
	}
	switch p := parent.(type) {
	case *ast.BinaryExpr, *ast.UnaryExpr, *ast.StarExpr, *ast.SelectorExpr, *ast.TypeAssertExpr, *ast.SliceExpr:
	case *ast.IndexExpr:
		if p.X != old {
			return text
		}
	case *ast.CallExpr:
		if p.Fun != old {
			return text
		}
	default:
		return text
	}
	return "(" + text + ")"
}

// asStatements splices the body of a function without results in place of
// the statement calling it.
func (in *inliner) asStatements() (*inlined, bool) {
	c := in.c
	stmt, ok := c.parentOf(in.call).(*ast.ExprStmt)
	if !ok || in.fn.Signature().Results().Len() != 0 || hasControl(in.info, in.decl.Body, true) {
		return nil, false
	}
	switch c.parentOf(stmt).(type) {
	case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
	default:
		return nil, false
	}
	with, ok := in.substitute(in.decl.Body)
	if !ok {
		return nil, false
	}
	list := in.decl.Body.List
	if len(list) == 0 {
		return &inlined{statement: stmt, imports: in.imports}, true
	}
	indent := c.lineIndent(stmt.Pos())
	braced := slices.ContainsFunc(list, declares)
	inner := indent
	if braced {
		inner += "\t"
	}
	from, to := list[0].Pos(), in.decl.Body.Rbrace
	edits := slices.Concat(in.renames, in.substituted(in.decl.Body, with))
	text := strings.TrimRight(reindentRange(in.file, in.tf, in.text, from, to, inner, edits), " \t\n")
	if braced {
		text = "{\n" + text + "\n" + indent + "}"
	} else {
		text = strings.TrimPrefix(text, inner)
	}
	return &inlined{text: text, statement: stmt, imports: in.imports}, true
}

// asLiteral calls a function literal holding the callee's body, which keeps
// its meaning whatever the body does.
func (in *inliner) asLiteral() *inlined {
	c := in.c
	var params, values []string
	named := slices.ContainsFunc(in.args, func(a inlineArg) bool { return a.name != nil })
	seen := map[ast.Expr]bool{}
	for _, a := range in.args {
		p := in.source(a.typ)
		if named {
			name := "_"
			if a.name != nil {
				name = a.name.Name
			}
			p = name + " " + p
		}
		params = append(params, p)
		if a.value != nil {
			seen[a.value] = true
			value := c.src(a.value)
			if a.prefix != "" {
				value = a.prefix + value
			}
			values = append(values, value)
		}
	}
	// Variadic and forwarded operands are passed as written.
	for _, arg := range in.call.Args {
		if !seen[arg] {
			values = append(values, c.src(arg))
		}
	}
	args := strings.Join(values, ", ")
	if in.call.Ellipsis.IsValid() {
		args += ellipsis
	}
	results := ""
	if in.decl.Type.Results != nil {
		results = " " + in.source(in.decl.Type.Results)
	}
	indent := c.lineIndent(in.call.Pos())
	body := reindentRange(in.file, in.tf, in.text, in.decl.Body.Pos(), in.decl.Body.End(), indent, in.renames)
	body = strings.TrimPrefix(body, indent)
	text := fmt.Sprintf("func(%s)%s %s(%s)", strings.Join(params, ", "), results, body, args)
	return &inlined{text: text, imports: in.imports}
}

// inlineVariable offers to replace a use of a local variable by the
// expression initializing it.
func (c *actionContext) inlineVariable() {
	plan, ok := c.planInlineVariable()
	if !ok {
		return
	}
	title := fmt.Sprintf("Inline variable %q", plan.use.Name)
	c.add(KindInlineVariable, title, func(context.Context) ([]FileChange, error) { return c.applyInlineVariable(plan) })
}

type inlineVarPlan struct {
	use    *ast.Ident
	v      *types.Var
	value  ast.Expr
	stmt   ast.Stmt // the declaring statement
	lhs    []ast.Expr
	remove bool // the use is the only one
}

// declarationStatement returns the statement declaring v, its left side and
// the expression initializing v.
func (c *actionContext) declarationStatement(v *types.Var) (stmt ast.Stmt, lhs []ast.Expr, value ast.Expr) {
	path, _ := astutil.PathEnclosingInterval(c.file, v.Pos(), v.Pos())
	if len(path) < 2 {
		return nil, nil, nil
	}
	id, ok := path[0].(*ast.Ident)
	if !ok {
		return nil, nil, nil
	}
	switch p := path[1].(type) {
	case *ast.AssignStmt:
		if p.Tok != token.DEFINE || len(p.Lhs) != len(p.Rhs) {
			return nil, nil, nil
		}
		if i := slices.Index(p.Lhs, ast.Expr(id)); i >= 0 {
			return p, p.Lhs, p.Rhs[i]
		}
	case *ast.ValueSpec:
		return specStatement(p, id, path)
	}
	return nil, nil, nil
}

// specStatement is declarationStatement for a "var" declaration, path
// leading to id, a name of spec.
func specStatement(spec *ast.ValueSpec, id *ast.Ident, path []ast.Node) (stmt ast.Stmt, lhs []ast.Expr, value ast.Expr) {
	if len(spec.Names) != len(spec.Values) || len(path) < 4 {
		return nil, nil, nil
	}
	decl, ok := path[2].(*ast.GenDecl)
	stmt, isStmt := path[3].(ast.Stmt)
	if !ok || !isStmt || len(decl.Specs) != 1 {
		return nil, nil, nil
	}
	for i, name := range spec.Names {
		lhs = append(lhs, name)
		if name == id {
			value = spec.Values[i]
		}
	}
	return stmt, lhs, value
}

func (c *actionContext) planInlineVariable() (*inlineVarPlan, bool) {
	use, ok := c.path[0].(*ast.Ident)
	if !ok {
		return nil, false
	}
	v, ok := c.info.Uses[use].(*types.Var)
	if !ok || v.IsField() || !isLocal(v) {
		return nil, false
	}
	stmt, lhs, value := c.declarationStatement(v)
	if value == nil || usableType(c.info.TypeOf(value)) == nil {
		return nil, false
	}
	// The variable must hold its initial value everywhere.
	changed := false
	note := func(w *types.Var, _ token.Pos) { changed = changed || w == v }
	mutations(c.info, c.file, note, note)
	if changed {
		return nil, false
	}
	uses := 0
	for _, obj := range c.info.Uses {
		if obj == v {
			uses++
		}
	}
	plan := &inlineVarPlan{use: use, v: v, value: value, stmt: stmt, lhs: lhs, remove: uses == 1}
	if !c.sameNamesAt(value, use.Pos()) || !c.inlinableValue(plan) {
		return nil, false
	}
	if plan.remove && !c.removableDeclaration(plan) {
		return nil, false
	}
	return plan, true
}

// sameNamesAt reports whether the names e refers to mean the same at pos.
func (c *actionContext) sameNamesAt(e ast.Expr, pos token.Pos) bool {
	same := true
	selected := map[*ast.Ident]bool{}
	ast.Inspect(e, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			selected[sel.Sel] = true
		}
		id, ok := n.(*ast.Ident)
		if !ok || selected[id] {
			return true
		}
		obj := c.info.Uses[id]
		if v, field := obj.(*types.Var); obj == nil || field && v.IsField() || obj.Pos() >= e.Pos() && obj.Pos() < e.End() {
			return true
		}
		same = same && c.lookup(id.Name, pos) == obj
		return true
	})
	return same
}

// inlinableValue reports whether evaluating plan's value at the use instead
// of at the declaration yields the same thing.
func (c *actionContext) inlinableValue(plan *inlineVarPlan) bool {
	value := plan.value
	if c.info.Types[value].Value != nil {
		return true
	}
	if c.repeatable(value) {
		return true
	}
	// Anything else may only move to the single use of the next statement,
	// with nothing evaluated in between.
	if !plan.remove || len(plan.lhs) != 1 {
		return false
	}
	var list []ast.Stmt
	switch p := c.parentOf(plan.stmt).(type) {
	case *ast.BlockStmt:
		list = p.List
	case *ast.CaseClause:
		list = p.Body
	case *ast.CommClause:
		list = p.Body
	}
	i := slices.Index(list, plan.stmt)
	if i < 0 || i+1 >= len(list) {
		return false
	}
	next := list[i+1]
	switch next.(type) {
	case *ast.ExprStmt, *ast.AssignStmt, *ast.ReturnStmt:
	default:
		return false
	}
	return next.Pos() <= plan.use.Pos() && plan.use.End() <= next.End() && c.evaluatedFirst(next, plan.use)
}

// repeatable reports whether e denotes the same value wherever and however
// often it is evaluated: it only reads variables that are never changed
// after their declaration, without creating anything.
func (c *actionContext) repeatable(e ast.Expr) bool {
	ok := true
	changed := map[*types.Var]bool{}
	note := func(w *types.Var, _ token.Pos) { changed[w] = true }
	mutations(c.info, c.file, note, note)
	ast.Inspect(e, func(n ast.Node) bool {
		if id, isIdent := n.(*ast.Ident); isIdent {
			v, isVar := c.info.Uses[id].(*types.Var)
			ok = ok && (!isVar || v.IsField() || isLocal(v) && !changed[v])
			return ok
		}
		ok = ok && c.repeatableNode(n)
		return ok
	})
	return ok
}

// repeatableNode reports whether evaluating the expression n again reads the
// same storage and creates nothing.
func (c *actionContext) repeatableNode(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.CompositeLit, *ast.FuncLit, *ast.IndexExpr, *ast.StarExpr, *ast.SliceExpr, *ast.TypeAssertExpr:
		return false
	case *ast.UnaryExpr:
		return n.Op != token.AND && n.Op != token.ARROW
	case *ast.CallExpr:
		_, basic := underlyingAs[*types.Basic](c.info.TypeOf(n))
		return c.info.Types[n.Fun].IsType() && basic
	case *ast.SelectorExpr:
		sel, found := c.info.Selections[n]
		return !found || !sel.Indirect() && sel.Kind() == types.FieldVal
	}
	return true
}

// evaluatedFirst reports whether use is evaluated before anything in stmt
// that could have an effect.
func (c *actionContext) evaluatedFirst(stmt ast.Stmt, use *ast.Ident) bool {
	if c.effectsBefore(use, stmt) {
		return false
	}
	first := true
	path, _ := astutil.PathEnclosingInterval(c.file, use.Pos(), use.End())
	for i := 1; i < len(path) && path[i] != ast.Node(stmt); i++ {
		switch n := path[i].(type) {
		case *ast.FuncLit:
			first = false
		case *ast.BinaryExpr:
			if (n.Op == token.LAND || n.Op == token.LOR) && ast.Node(n.Y) == path[i-1] {
				first = false
			}
		}
	}
	return first
}

// removableDeclaration reports whether the declaration can lose plan's
// variable.
func (c *actionContext) removableDeclaration(plan *inlineVarPlan) bool {
	if len(plan.lhs) == 1 {
		switch c.parentOf(plan.stmt).(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			return true
		}
		return false
	}
	// Blanking one of several names must leave something declared.
	return slices.ContainsFunc(plan.lhs, func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name != "_" && c.info.Defs[id] != nil && c.info.Defs[id] != plan.v
	})
}

func (c *actionContext) applyInlineVariable(plan *inlineVarPlan) ([]FileChange, error) {
	imports := c.imports()
	text, err := c.inlinedValue(plan, imports)
	if err != nil {
		return nil, err
	}
	edits := []Edit{c.edit(plan.use.Pos(), plan.use.End(), text)}
	if plan.remove {
		edits = append(edits, c.dropVariable(plan)...)
	}
	return c.changeImporting(imports, edits...)
}

// inlinedValue spells plan's value for its use, converted to the variable's
// type where the declaration did so.
func (c *actionContext) inlinedValue(plan *inlineVarPlan, imports *importSet) (string, error) {
	text := c.src(plan.value)
	untyped := false
	if c.info.Types[plan.value].Value != nil {
		tv, err := types.Eval(c.fset, c.pkg, plan.use.Pos(), text)
		untyped = err != nil || !types.Identical(types.Default(tv.Type), plan.v.Type())
	}
	if !untyped && types.Identical(types.Default(c.info.TypeOf(plan.value)), plan.v.Type()) {
		return parenthesize(c.parentOf(plan.use), plan.use, plan.value, text), nil
	}
	name, err := imports.typeString(plan.v.Type())
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(name, "*") || strings.HasPrefix(name, "<-") || strings.HasPrefix(name, "func") {
		name = "(" + name + ")"
	}
	return name + "(" + text + ")", nil
}

// dropVariable returns the edits removing plan's variable from its
// declaration.
func (c *actionContext) dropVariable(plan *inlineVarPlan) []Edit {
	if len(plan.lhs) == 1 {
		start := c.off(plan.stmt.Pos()) - len(c.lineIndent(plan.stmt.Pos()))
		end := c.off(plan.stmt.End())
		if end < len(c.text) && c.text[end] == '\n' {
			end++
		}
		return []Edit{{Range: Range{StartOffset: start, EndOffset: end}}}
	}
	var edits []Edit
	for _, e := range plan.lhs {
		if id, ok := e.(*ast.Ident); ok && c.info.Defs[id] == plan.v {
			edits = append(edits, c.edit(id.Pos(), id.End(), "_"))
		}
	}
	return edits
}
