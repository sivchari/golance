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

// removableParam identifies a parameter nothing in its function reads.
type removableParam struct {
	decl *ast.FuncDecl
	fn   *types.Func
	// index is the parameter's position in the flattened list; field and
	// name locate it in the syntax, name being -1 for an unnamed one.
	index, field, name int
}

// removeUnusedParam offers to delete the unused parameter at the cursor from
// a function and from every call of it.
func (c *actionContext) removeUnusedParam() {
	param, ok := c.unusedParamAt()
	if !ok {
		return
	}
	// Calls within the package are checked now; those elsewhere when the
	// action is applied.
	if _, err := c.paramCallEdits(c.cp, param); err != nil {
		return
	}
	external := param.fn.Exported() && c.pkg.Name() != "main"
	if external && c.q.Workspace == nil {
		return
	}
	c.add(KindRemoveUnusedParam, "Remove unused parameter", func(ctx context.Context) ([]FileChange, error) {
		return c.applyRemoveParam(ctx, param, external)
	})
}

// unusedParamAt returns the unused parameter of a top-level function at the
// selection.
func (c *actionContext) unusedParamAt() (removableParam, bool) {
	decl, _ := enclosing[*ast.FuncDecl](c.path)
	if decl == nil || !c.signatureFree(decl) {
		return removableParam{}, false
	}
	fn, ok := c.info.Defs[decl.Name].(*types.Func)
	if !ok {
		return removableParam{}, false
	}
	index := 0
	for i, field := range decl.Type.Params.List {
		if c.start >= field.Pos() && c.end <= field.End() {
			p := removableParam{decl: decl, fn: fn, index: index, field: i, name: -1}
			return p, len(field.Names) == 0 || c.selectUnused(&p, field)
		}
		index += max(len(field.Names), 1)
	}
	return removableParam{}, false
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
func (c *actionContext) selectUnused(p *removableParam, field *ast.Field) bool {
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

// paramCallEdits returns, per file of cp, the edits dropping the argument for
// param from each call. It fails if the function is referred to other than
// by a call, or an argument cannot be dropped without effect.
func (c *actionContext) paramCallEdits(cp *check.CheckedPackage, param removableParam) (map[*ast.File][]Edit, error) {
	info := cp.Info()
	out := map[*ast.File][]Edit{}
	for id, obj := range info.Uses {
		if !c.refersTo(obj, param.fn) {
			continue
		}
		file := fileHolding(cp.Files(), id.Pos())
		if file == nil || ast.IsGenerated(file) {
			return nil, unsafef("a reference is in a file that cannot be edited")
		}
		call := callOf(file, id)
		if call == nil {
			return nil, unsafef("%s is used as a value", param.fn.Name())
		}
		edit, err := dropArgument(info, cp.FileSet().File(file.Pos()), call, param)
		if err != nil {
			return nil, err
		}
		out[file] = append(out[file], edit)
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

func dropArgument(info *types.Info, tf *token.File, call *ast.CallExpr, param removableParam) (Edit, error) {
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
	if err := checkDroppable(info, call.Args[i:last+1]); err != nil {
		return Edit{}, err
	}
	from, to := argumentSpan(call, i, variadic)
	return Edit{Range: rangeOf(tf, from, to)}, nil
}

func checkDroppable(info *types.Info, args []ast.Expr) error {
	for _, arg := range args {
		if !sideEffectFree(info, arg) {
			return unsafef("an argument may have effects")
		}
		if lastUseIn(info, arg) {
			return unsafef("removing an argument would leave a variable unused")
		}
	}
	return nil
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
func (c *actionContext) withoutParam(param removableParam) Edit {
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

func (c *actionContext) applyRemoveParam(ctx context.Context, param removableParam, external bool) ([]FileChange, error) {
	packages := []*check.CheckedPackage{c.cp}
	if external {
		referrers, err := c.q.Workspace.Referrers(ctx, c.q.File, c.off(param.decl.Name.Pos()))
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
	edits.add(c.cp, c.file, c.withoutParam(param))
	for _, cp := range packages {
		if errs := compileErrors(cp); len(errs) > 0 {
			return nil, unsafef("package %s has errors: %s", cp.PkgPath(), errs[0].Message)
		}
		calls, err := c.paramCallEdits(cp, param)
		if err != nil {
			return nil, err
		}
		for file, es := range calls {
			edits.add(cp, file, es...)
		}
	}
	if err := c.constrainedCallEdits(ctx, param, edits); err != nil {
		return nil, err
	}
	return edits.changes()
}

// constrainedCallEdits adds the edits dropping the argument for param from
// the calls in the files that build constraints keep out of the declaring
// package, each of which is checked apart from it. It fails if such a file
// leaves a use of the function in doubt.
func (c *actionContext) constrainedCallEdits(ctx context.Context, param removableParam, edits pendingEdits) error {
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
		if declaresFunc(file, param.fn.Name()) {
			return refuse("declares another " + param.fn.Name())
		}
		if namesUnresolved(cp.Info(), file, param.fn.Name()) {
			return refuse("has a use of " + param.fn.Name() + " the type checker cannot resolve")
		}
		calls, err := c.paramCallEdits(cp, param)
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
