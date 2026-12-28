package langfeat

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/check"
)

// funcParam identifies a parameter of a top-level function.
type funcParam struct {
	decl *ast.FuncDecl
	fn   *types.Func
	// index is the parameter's position in the flattened list; field and
	// name locate it in the syntax, name being -1 for an unnamed one.
	index, field, name int
}

// signatureChange is a change to the parameters of a function, made to its
// declaration and to every call of it.
type signatureChange struct {
	decl *ast.FuncDecl
	fn   *types.Func
	// params is the edit to the declaration.
	params Edit
	// call returns the edits to a call of the function in file of cp.
	call func(cp *check.CheckedPackage, file *ast.File, call *ast.CallExpr) ([]Edit, error)
}

// removeUnusedParam offers to delete the unused parameter at the cursor from
// a function and from every call of it.
func (c *actionContext) removeUnusedParam() {
	param, ok := c.unusedParamAt()
	if !ok {
		return
	}
	c.offerSignatureChange(KindRemoveUnusedParam, "Remove unused parameter", signatureChange{
		decl: param.decl, fn: param.fn, params: c.withoutParam(param),
		call: func(cp *check.CheckedPackage, file *ast.File, call *ast.CallExpr) ([]Edit, error) {
			edit, err := dropArgument(cp.Info(), cp.FileSet().File(file.Pos()), call, param)
			return []Edit{edit}, err
		},
	})
}

// moveParam offers to swap the parameter at the cursor with the one before or
// after it, and the arguments of every call with them. The variadic parameter
// stays last.
func (c *actionContext) moveParam() {
	p, ok := c.paramAt()
	if !ok {
		return
	}
	params, at := p.decl.Type.Params, p.index
	// The cursor on the type of a group stands for its first name.
	for i, name := range params.List[p.field].Names {
		if name.Pos() <= c.start && c.end <= name.End() {
			at += i
			break
		}
	}
	movable := params.NumFields()
	if p.fn.Signature().Variadic() {
		movable--
	}
	// Such a comment could end up beside another parameter.
	if slices.ContainsFunc(c.file.Comments, func(g *ast.CommentGroup) bool { return params.Pos() < g.Pos() && g.Pos() < params.End() }) {
		return
	}
	for _, move := range []struct {
		kind, title string
		first       int
	}{{KindMoveParamLeft, "Move parameter left", at - 1}, {KindMoveParamRight, "Move parameter right", at}} {
		if move.first < 0 || move.first+1 >= movable || !c.q.Wants(move.kind) {
			continue
		}
		c.offerSignatureChange(move.kind, move.title, signatureChange{
			decl: p.decl, fn: p.fn, params: c.swappedParams(params, move.first),
			call: func(cp *check.CheckedPackage, file *ast.File, call *ast.CallExpr) ([]Edit, error) {
				return swapArguments(cp, file, call, move.first)
			},
		})
	}
}

// swappedParams returns the edit that exchanges the parameters at i and i+1,
// naming together the neighbours that then share a type.
func (c *actionContext) swappedParams(params *ast.FieldList, i int) Edit {
	var names, typs []string
	for _, field := range params.List {
		if len(field.Names) == 0 {
			names, typs = append(names, ""), append(typs, c.src(field.Type))
		}
		for _, name := range field.Names {
			names, typs = append(names, name.Name), append(typs, c.src(field.Type))
		}
	}
	names[i], names[i+1] = names[i+1], names[i]
	typs[i], typs[i+1] = typs[i+1], typs[i]

	list := make([]string, len(names))
	for j, name := range names {
		switch {
		case name == "":
			list[j] = typs[j]
		case j+1 < len(typs) && typs[j+1] == typs[j]:
			list[j] = name
		default:
			list[j] = name + " " + typs[j]
		}
	}
	return c.edit(params.Opening+1, params.Closing, strings.Join(list, ", "))
}

// swapArguments returns the edits that exchange the arguments at i and i+1 of
// call. It fails if evaluating them in the other order could matter.
func swapArguments(cp *check.CheckedPackage, file *ast.File, call *ast.CallExpr, i int) ([]Edit, error) {
	if i+1 >= len(call.Args) {
		return nil, unsafef("a call passes another call's results through")
	}
	a, b := call.Args[i], call.Args[i+1]
	// A constant is the same whenever it is evaluated.
	constant := func(e ast.Expr) bool { return cp.Info().Types[e].Value != nil || cp.Info().Types[e].IsNil() }
	if !constant(a) && !constant(b) && (!sideEffectFree(cp.Info(), a) || !sideEffectFree(cp.Info(), b)) {
		return nil, unsafef("an argument may have effects")
	}
	stray := func(g *ast.CommentGroup) bool {
		inside := func(arg ast.Expr) bool { return arg.Pos() <= g.Pos() && g.End() <= arg.End() }
		return call.Lparen < g.Pos() && g.Pos() < call.Rparen && !slices.ContainsFunc(call.Args, inside)
	}
	if slices.ContainsFunc(file.Comments, stray) {
		return nil, unsafef("a comment in a call could end up beside another argument")
	}
	tf := cp.FileSet().File(file.Pos())
	text, ok := cp.FileText(tf.Name())
	if !ok {
		return nil, unsafef("no content for %s", tf.Name())
	}
	src := func(e ast.Expr) string { return string(text[tf.Offset(e.Pos()):tf.Offset(e.End())]) }
	return []Edit{
		{Range: rangeOf(tf, a.Pos(), a.End()), NewText: src(b)},
		{Range: rangeOf(tf, b.Pos(), b.End()), NewText: src(a)},
	}, nil
}

// offerSignatureChange offers change if the calls within the package, which
// are checked now, can follow it. Those elsewhere are checked when the action
// is applied.
func (c *actionContext) offerSignatureChange(kind, title string, change signatureChange) {
	if _, err := c.callEdits(c.cp, change); err != nil {
		return
	}
	external := change.fn.Exported() && c.pkg.Name() != mainPackage
	if external && c.q.Workspace == nil {
		return
	}
	c.add(kind, title, func(ctx context.Context) ([]FileChange, error) {
		return c.applySignatureChange(ctx, change, external)
	})
}

// paramAt returns the parameters at the selection, those of one field, if only
// the callers of their function depend on its signature. The index is that of
// the field's first.
func (c *actionContext) paramAt() (funcParam, bool) {
	decl, _ := enclosing[*ast.FuncDecl](c.path)
	if decl == nil {
		return funcParam{}, false
	}
	index := 0
	for i, field := range decl.Type.Params.List {
		if c.start >= field.Pos() && c.end <= field.End() {
			fn, ok := c.info.Defs[decl.Name].(*types.Func)
			return funcParam{decl: decl, fn: fn, index: index, field: i, name: -1}, ok && c.signatureFree(decl)
		}
		index += max(len(field.Names), 1)
	}
	return funcParam{}, false
}

// unusedParamAt returns the unused parameter of a top-level function at the
// selection.
func (c *actionContext) unusedParamAt() (funcParam, bool) {
	p, ok := c.paramAt()
	if !ok {
		return funcParam{}, false
	}
	field := p.decl.Type.Params.List[p.field]
	return p, len(field.Names) == 0 || c.selectUnused(&p, field)
}

// signatureFree reports whether nothing but its callers depends on the
// signature of decl, as far as can be told from the declaration.
func (c *actionContext) signatureFree(decl *ast.FuncDecl) bool {
	if decl.Recv != nil || decl.Body == nil || len(compileErrors(c.cp)) > 0 {
		return false
	}
	directive := decl.Doc != nil && slices.ContainsFunc(decl.Doc.List, func(x *ast.Comment) bool {
		return strings.HasPrefix(x.Text, "//export ") || strings.HasPrefix(x.Text, "//go:")
	})
	test := strings.HasSuffix(c.q.File, "_test.go") && slices.ContainsFunc([]string{"Test", "Benchmark", "Fuzz"}, func(p string) bool {
		return strings.HasPrefix(decl.Name.Name, p)
	})
	return !directive && !test
}

// selectUnused points p at the name of field under the selection, reporting
// whether nothing reads it.
func (c *actionContext) selectUnused(p *funcParam, field *ast.Field) bool {
	for j, name := range field.Names {
		if len(field.Names) > 1 && (c.start < name.Pos() || c.end > name.End()) {
			continue
		}
		p.index, p.name = p.index+j, j
		obj := c.info.Defs[name]
		return name.Name == "_" || obj != nil && !usesObject(c.info, p.decl.Body, obj)
	}
	return false
}

func usesObject(info *types.Info, n ast.Node, obj types.Object) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && info.Uses[id] == obj {
			found = true
		}
		return !found
	})
	return found
}

// callEdits returns, per file of cp, the edits that bring the calls in cp up to
// change. It fails if the function is referred to other than by a call, or a
// call cannot follow the change.
func (c *actionContext) callEdits(cp *check.CheckedPackage, change signatureChange) (map[*ast.File][]Edit, error) {
	out := map[*ast.File][]Edit{}
	for id, obj := range cp.Info().Uses {
		if !c.refersTo(obj, change.fn) {
			continue
		}
		file := fileHolding(cp.Files(), id.Pos())
		if file == nil || ast.IsGenerated(file) {
			return nil, unsafef("a reference is in a file that cannot be edited")
		}
		call := callOf(file, id)
		if call == nil {
			return nil, unsafef("%s is used as a value", change.fn.Name())
		}
		edits, err := change.call(cp, file, call)
		if err != nil {
			return nil, err
		}
		out[file] = append(out[file], edits...)
	}
	return out, nil
}

// refersTo reports whether obj is the function fn of the queried package,
// which another package sees as an object of its own.
func (c *actionContext) refersTo(obj types.Object, fn *types.Func) bool {
	f, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	f = f.Origin()
	return f == fn || f.Pkg() != nil && f.Pkg().Path() == c.cp.PkgPath() && f.Name() == fn.Name() && f.Signature().Recv() == nil
}

func fileHolding(files []*ast.File, pos token.Pos) *ast.File {
	i := slices.IndexFunc(files, func(f *ast.File) bool { return f.FileStart <= pos && pos < f.FileEnd })
	if i < 0 {
		return nil
	}
	return files[i]
}

// callOf returns the call whose function id names, if any.
func callOf(file *ast.File, id *ast.Ident) *ast.CallExpr {
	path, _ := astutil.PathEnclosingInterval(file, id.Pos(), id.End())
	var fun ast.Expr = id
	for _, n := range path[1:] {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if n.Sel != fun {
				return nil
			}
			fun = n
		case *ast.ParenExpr:
			fun = n
		case *ast.IndexExpr:
			fun = n
		case *ast.IndexListExpr:
			fun = n
		case *ast.CallExpr:
			if n.Fun == fun {
				return n
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

func dropArgument(info *types.Info, tf *token.File, call *ast.CallExpr, param funcParam) (Edit, error) {
	sig := param.fn.Signature()
	if len(call.Args) == 1 {
		if tuple, ok := info.TypeOf(call.Args[0]).(*types.Tuple); ok && tuple.Len() > 1 {
			return Edit{}, unsafef("a call passes another call's results through")
		}
	}
	i := param.index
	variadic := sig.Variadic() && i == sig.Params().Len()-1
	if i >= len(call.Args) {
		if variadic {
			return Edit{}, nil
		}
		return Edit{}, unsafef("unexpected argument count")
	}
	last := i
	if variadic {
		last = len(call.Args) - 1
	}
	for _, arg := range call.Args[i : last+1] {
		if !sideEffectFree(info, arg) {
			return Edit{}, unsafef("an argument may have effects")
		}
		if lastUseIn(info, arg) {
			return Edit{}, unsafef("removing an argument would leave a variable unused")
		}
	}
	from, to := argumentSpan(call, i, variadic)
	return Edit{Range: rangeOf(tf, from, to)}, nil
}

// argumentSpan returns the text to delete, with its comma, for the argument
// at i, or with variadic for all from i on.
func argumentSpan(call *ast.CallExpr, i int, variadic bool) (from, to token.Pos) {
	switch {
	case i > 0 && (variadic || i == len(call.Args)-1):
		to = call.Args[i].End()
		if variadic {
			to = call.Args[len(call.Args)-1].End()
		}
		if call.Ellipsis.IsValid() {
			to = call.Ellipsis + token.Pos(len("..."))
		}
		return call.Args[i-1].End(), to
	case i+1 < len(call.Args) && !variadic:
		return call.Args[i].Pos(), call.Args[i+1].Pos()
	default:
		return call.Args[i].Pos(), call.Rparen
	}
}

// lastUseIn reports whether e holds the only use of some local variable
// declared by a statement, which would then be unused.
func lastUseIn(info *types.Info, e ast.Expr) bool {
	only := false
	ast.Inspect(e, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		v, ok := info.Uses[id].(*types.Var)
		if !ok || v.IsField() || !isLocal(v) || isParameter(info, v) {
			return true
		}
		for use, obj := range info.Uses {
			if obj == v && (use.Pos() < e.Pos() || use.Pos() >= e.End()) {
				return true
			}
		}
		only = true
		return true
	})
	return only
}

// isParameter reports whether v belongs to a signature, which Go does not
// require to be used.
func isParameter(info *types.Info, v *types.Var) bool {
	for node, scope := range info.Scopes {
		ft, ok := node.(*ast.FuncType)
		if !ok || scope != v.Parent() {
			continue
		}
		return v.Pos() < ft.End()
	}
	return false
}

// withoutParam returns the edits removing param from the declaration.
func (c *actionContext) withoutParam(param funcParam) Edit {
	fields := param.decl.Type.Params.List
	field := fields[param.field]
	span := func(items []ast.Node, i int) Edit {
		switch {
		case i+1 < len(items):
			return c.edit(items[i].Pos(), items[i+1].Pos(), "")
		case i > 0:
			return c.edit(items[i-1].End(), items[i].End(), "")
		default:
			return c.edit(items[i].Pos(), param.decl.Type.Params.Closing, "")
		}
	}
	if len(field.Names) > 1 {
		return span(nodes(field.Names), param.name)
	}
	return span(nodes(fields), param.field)
}

func (c *actionContext) applySignatureChange(ctx context.Context, change signatureChange, external bool) ([]FileChange, error) {
	packages := []*check.CheckedPackage{c.cp}
	if external {
		referrers, err := c.q.Workspace.Referrers(ctx, c.q.File, c.off(change.decl.Name.Pos()))
		if err != nil {
			return nil, err
		}
		for _, cp := range referrers {
			if cp.PkgPath() != c.cp.PkgPath() {
				packages = append(packages, cp)
			}
		}
	}

	edits := pendingEdits{}
	edits.add(c.cp, c.file, change.params)
	for _, cp := range packages {
		if errs := compileErrors(cp); len(errs) > 0 {
			return nil, unsafef("package %s has errors: %s", cp.PkgPath(), errs[0].Message)
		}
		calls, err := c.callEdits(cp, change)
		if err != nil {
			return nil, err
		}
		for file, es := range calls {
			edits.add(cp, file, es...)
		}
	}
	if err := c.constrainedCallEdits(ctx, change, edits); err != nil {
		return nil, err
	}
	return edits.changes()
}

// constrainedCallEdits adds the edits that bring up to change the calls in the
// files that build constraints keep out of the declaring package, each of
// which is checked apart from it. It fails if such a file leaves a use of the
// function in doubt.
func (c *actionContext) constrainedCallEdits(ctx context.Context, change signatureChange, edits pendingEdits) error {
	files, err := c.constrainedFiles()
	if err != nil {
		return err
	}
	for _, name := range files {
		refuse := func(reason string) error {
			return unsafef("%s, which build constraints exclude, %s", filepath.Base(name), reason)
		}
		if c.q.Workspace == nil {
			return refuse("cannot be checked")
		}
		cp, err := c.q.Workspace.Package(ctx, check.ExcludedPkgPath(c.cp.PkgPath(), name))
		if err != nil {
			return refuse("cannot be checked: " + err.Error())
		}
		i := slices.IndexFunc(cp.Files(), func(f *ast.File) bool { return cp.FileSet().File(f.FileStart).Name() == name })
		syntax := func(d check.Diag) bool { return d.Source == check.SourceSyntax && d.File == name }
		if i < 0 || slices.ContainsFunc(compileErrors(cp), syntax) {
			return refuse("does not parse")
		}
		file := cp.Files()[i]
		if declaresFunc(file, change.fn.Name()) {
			return refuse("declares another " + change.fn.Name())
		}
		if namesUnresolved(cp.Info(), file, change.fn.Name()) {
			return refuse("has a use of " + change.fn.Name() + " the type checker cannot resolve")
		}
		calls, err := c.callEdits(cp, change)
		if err != nil {
			return err
		}
		if es := calls[file]; len(es) > 0 {
			edits.add(cp, file, es...)
		}
	}
	return nil
}

// constrainedFiles returns the files of the queried package's directory that
// declare its package without being part of it.
func (c *actionContext) constrainedFiles() ([]string, error) {
	entries, err := os.ReadDir(c.cp.Dir())
	if err != nil {
		return nil, unsafef("list the package's directory: %v", err)
	}
	checked := map[string]bool{}
	for _, f := range c.cp.Files() {
		checked[c.cp.FileSet().File(f.FileStart).Name()] = true
	}
	var out []string
	for _, entry := range entries {
		base := entry.Name()
		name := filepath.Join(c.cp.Dir(), base)
		// The go command never builds a file named like the last two.
		if entry.IsDir() || checked[name] || !strings.HasSuffix(base, ".go") || strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") {
			continue
		}
		src, err := c.readFile(name)
		if err != nil {
			return nil, unsafef("read %s: %v", base, err)
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.PackageClauseOnly)
		if err == nil && f.Name.Name == c.cp.Package().Name() {
			out = append(out, name)
		}
	}
	return out, nil
}

// declaresFunc reports whether file declares a function called name.
func declaresFunc(file *ast.File, name string) bool {
	return slices.ContainsFunc(file.Decls, func(d ast.Decl) bool {
		fn, ok := d.(*ast.FuncDecl)
		return ok && fn.Recv == nil && fn.Name.Name == name
	})
}

// namesUnresolved reports whether file writes name where the type checker did
// not say what it stands for.
func namesUnresolved(info *types.Info, file *ast.File, name string) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id != file.Name && id.Name == name && info.ObjectOf(id) == nil {
			found = true
		}
		return !found
	})
	return found
}

// pendingEdits collects the edits to make, per file name.
type pendingEdits map[string]*fileEdits

type fileEdits struct {
	cp    *check.CheckedPackage
	file  *ast.File
	edits []Edit
}

// add records edits to file of cp, once each.
func (p pendingEdits) add(cp *check.CheckedPackage, file *ast.File, edits ...Edit) {
	name := cp.FileSet().File(file.Pos()).Name()
	f := p[name]
	if f == nil {
		f = &fileEdits{cp: cp, file: file}
		p[name] = f
	}
	for _, e := range edits {
		if e != (Edit{}) && !slices.Contains(f.edits, e) {
			f.edits = append(f.edits, e)
		}
	}
}

// changes returns the collected edits, also dropping the imports they leave
// unused.
func (p pendingEdits) changes() ([]FileChange, error) {
	var out []FileChange
	for _, name := range slices.Sorted(maps.Keys(p)) {
		f := p[name]
		if len(f.edits) == 0 {
			continue
		}
		text, ok := f.cp.FileText(name)
		if !ok {
			return nil, unsafef("no content for %s", name)
		}
		tf := f.cp.FileSet().File(f.file.Pos())
		orphaned := orphanedImports(f.cp.Info(), f.file, tf, text, f.edits)
		res, err := rewriteSource(name, text, slices.Concat(f.edits, orphaned))
		if err != nil {
			return nil, err
		}
		out = append(out, FileChange{File: name, Edits: res, Before: text})
	}
	return out, nil
}

// orphanedImports returns the edits removing the imports of file whose every
// use the edits delete.
func orphanedImports(info *types.Info, file *ast.File, tf *token.File, text []byte, edits []Edit) []Edit {
	used, survives := map[*types.PkgName]bool{}, map[*types.PkgName]bool{}
	// Walking the file is much cheaper than walking every use in the package.
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if pn, ok := info.Uses[id].(*types.PkgName); ok {
			used[pn] = true
			at := tf.Offset(id.Pos())
			if !slices.ContainsFunc(edits, func(e Edit) bool { return e.Range.StartOffset <= at && at < e.Range.EndOffset }) {
				survives[pn] = true
			}
		}
		return true
	})

	var out []Edit
	for _, spec := range file.Imports {
		pn := info.PkgNameOf(spec)
		if pn == nil || pn.Name() == "." || pn.Name() == "_" || !used[pn] || survives[pn] {
			continue
		}
		if !slices.ContainsFunc(edits, func(e Edit) bool { return qualifies(e.NewText, pn.Name()) }) {
			out = append(out, removeImportEdit(file, tf, text, spec))
		}
	}
	return out
}

// checkedContent serves a checked package's own file contents.
type checkedContent struct{ cp *check.CheckedPackage }

// ReadFile implements overlay.FileReader.
func (r checkedContent) ReadFile(path string) ([]byte, error) {
	if text, ok := r.cp.FileText(path); ok {
		return text, nil
	}
	return nil, fmt.Errorf("langfeat: %s is not part of the checked package", path)
}

// compileErrors returns cp's errors, leaving out the soft ones such as unused
// variables.
func compileErrors(cp *check.CheckedPackage) []check.Diag {
	return slices.DeleteFunc(check.Diagnostics(cp, checkedContent{cp}), func(d check.Diag) bool {
		return d.Severity != check.SeverityError
	})
}
