package analysis

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	goanalysis "golang.org/x/tools/go/analysis"
)

// This file holds golance's own analyzers for unexported declarations and
// parameters nothing uses. Both stay silent whenever a use could exist that
// the package's syntax does not show.

var unusedparamsAnalyzer = &goanalysis.Analyzer{
	Name: nameUnusedParams,
	Doc:  "check for parameters of unexported functions that are never used",
	URL:  goplsAnalysisDocs + nameUnusedParams,
	Run:  runUnusedParams,
}

var unusedfuncAnalyzer = &goanalysis.Analyzer{
	Name: nameUnusedFunc,
	Doc:  "check for unexported declarations that are never used",
	URL:  goplsAnalysisDocs + nameUnusedFunc,
	Run:  runUnusedFunc,
}

// funcDecls is what the unused analyzers know about a package's functions.
type funcDecls struct {
	// interfaceMethods holds the method names of every interface mentioned:
	// a method with such a name may be required, whether or not it is called.
	interfaceMethods map[string]bool
	// externalNames holds the names compiler directives make visible to
	// other code.
	externalNames map[string]bool
}

func collectFuncDecls(pass *goanalysis.Pass) funcDecls {
	d := funcDecls{interfaceMethods: map[string]bool{}, externalNames: map[string]bool{}}
	for _, tv := range pass.TypesInfo.Types {
		if tv.Type == nil {
			continue
		}
		if iface, ok := tv.Type.Underlying().(*types.Interface); ok {
			for m := range iface.Methods() {
				d.interfaceMethods[m.Name()] = true
			}
		}
	}
	for _, f := range pass.Files {
		for _, group := range f.Comments {
			for _, c := range group.List {
				fields := strings.Fields(c.Text)
				if len(fields) > 1 && (fields[0] == "//go:linkname" || fields[0] == "//export") {
					d.externalNames[fields[1]] = true
				}
			}
		}
	}
	return d
}

// candidate returns the function fn declares if it is private to the package
// and only reachable through its syntax.
func (d funcDecls) candidate(pass *goanalysis.Pass, fn *ast.FuncDecl) *types.Func {
	name := fn.Name.Name
	switch {
	case fn.Body == nil, fn.Name.IsExported(), name == "_":
		return nil
	case fn.Recv == nil && (name == "init" || name == "main"):
		return nil
	case fn.Recv != nil && d.interfaceMethods[name]:
		return nil
	case d.externalNames[name]:
		return nil
	}
	obj, _ := pass.TypesInfo.Defs[fn.Name].(*types.Func)
	return obj
}

// calledIdents returns the identifiers naming the function of a call.
func calledIdents(files []*ast.File) map[*ast.Ident]bool {
	out := make(map[*ast.Ident]bool)
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fun := ast.Unparen(call.Fun)
			switch x := fun.(type) {
			case *ast.IndexExpr:
				fun = x.X
			case *ast.IndexListExpr:
				fun = x.X
			}
			switch x := fun.(type) {
			case *ast.Ident:
				out[x] = true
			case *ast.SelectorExpr:
				out[x.Sel] = true
			}
			return true
		})
	}
	return out
}

// isStub reports whether body only marks a function as not yet written.
func isStub(info *types.Info, body *ast.BlockStmt) bool {
	switch len(body.List) {
	case 0:
		return true
	case 1:
		stmt, ok := body.List[0].(*ast.ExprStmt)
		if !ok {
			return false
		}
		call, ok := stmt.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		fun, ok := call.Fun.(*ast.Ident)
		return ok && info.Uses[fun] == types.Universe.Lookup("panic")
	}
	return false
}

func usedObjects(info *types.Info, body ast.Node) map[types.Object]bool {
	out := make(map[types.Object]bool)
	ast.Inspect(body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if obj := info.Uses[id]; obj != nil {
				out[obj] = true
			}
		}
		return true
	})
	return out
}

func runUnusedParams(pass *goanalysis.Pass) (any, error) {
	info := pass.TypesInfo
	decls := collectFuncDecls(pass)

	// A function used as a value has a signature someone else relies on.
	called := calledIdents(pass.Files)
	asValue := make(map[*types.Func]bool)
	for id, obj := range info.Uses {
		if f, ok := obj.(*types.Func); ok && !called[id] {
			asValue[f.Origin()] = true
		}
	}

	inspectSources(pass, func(_ *ast.File, n ast.Node) {
		fn, ok := n.(*ast.FuncDecl)
		if !ok {
			return
		}
		obj := decls.candidate(pass, fn)
		if obj == nil || asValue[obj] || isStub(info, fn.Body) {
			return
		}
		used := usedObjects(info, fn.Body)
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				param := info.Defs[name]
				if name.Name == "_" || param == nil || used[param] {
					continue
				}
				pass.Report(goanalysis.Diagnostic{
					Pos:      name.Pos(),
					End:      name.End(),
					Category: nameUnusedParams,
					Message:  "unused parameter: " + name.Name,
					SuggestedFixes: []goanalysis.SuggestedFix{{
						Message:   "Rename to _",
						TextEdits: []goanalysis.TextEdit{{Pos: name.Pos(), End: name.End(), NewText: []byte("_")}},
					}},
				})
			}
		}
	})
	return nil, nil
}

// usedFuncs returns the functions referred to from outside their own body.
func usedFuncs(pass *goanalysis.Pass) map[*types.Func]bool {
	used := make(map[*types.Func]bool)
	for _, f := range pass.Files {
		for _, decl := range f.Decls {
			var self types.Object
			if fn, ok := decl.(*ast.FuncDecl); ok {
				self = pass.TypesInfo.Defs[fn.Name]
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if obj, ok := pass.TypesInfo.Uses[id].(*types.Func); ok && obj.Origin() != self {
						used[obj.Origin()] = true
					}
				}
				return true
			})
		}
	}
	return used
}

// deletionRange returns the source to delete to remove n: its doc comment,
// itself and the blank space after it.
func deletionRange(pass *goanalysis.Pass, n ast.Node, doc *ast.CommentGroup) (from, to token.Pos) {
	from, to = n.Pos(), n.End()
	if doc != nil {
		from = doc.Pos()
	}
	tf := pass.Fset.File(n.Pos())
	content, err := pass.ReadFile(tf.Name())
	if err != nil {
		return from, to
	}
	end := tf.Offset(to)
	for end < len(content) && strings.IndexByte(" \t\r\n", content[end]) >= 0 {
		end++
	}
	return from, tf.Pos(end)
}

func funcKind(fn *ast.FuncDecl) string {
	if fn.Recv != nil {
		return "method"
	}
	return "function"
}

// reportUnused flags the declaration of name, offering its deletion if from
// is valid.
func reportUnused(pass *goanalysis.Pass, kind string, name *ast.Ident, from, to token.Pos) {
	d := goanalysis.Diagnostic{
		Pos:     name.Pos(),
		End:     name.End(),
		Message: fmt.Sprintf("%s %q is unused", kind, name.Name),
	}
	if from.IsValid() {
		d.SuggestedFixes = []goanalysis.SuggestedFix{{
			Message:   fmt.Sprintf("Delete %s %q", kind, name.Name),
			TextEdits: []goanalysis.TextEdit{{Pos: from, End: to}},
		}}
	}
	pass.Report(d)
}

// usedOutside reports the package-level objects referred to from outside
// their own declaration. A method receiver does not use its type.
func usedOutside(pass *goanalysis.Pass) map[types.Object]bool {
	used := make(map[types.Object]bool)
	for _, f := range pass.Files {
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				collectUses(pass.TypesInfo, decl, nil, used)
				continue
			}
			for _, spec := range gen.Specs {
				collectUses(pass.TypesInfo, spec, specObjects(pass.TypesInfo, spec), used)
			}
		}
	}
	return used
}

func specObjects(info *types.Info, spec ast.Spec) map[types.Object]bool {
	out := make(map[types.Object]bool)
	switch s := spec.(type) {
	case *ast.TypeSpec:
		out[info.Defs[s.Name]] = true
	case *ast.ValueSpec:
		for _, name := range s.Names {
			out[info.Defs[name]] = true
		}
	}
	return out
}

func collectUses(info *types.Info, root ast.Node, own, used map[types.Object]bool) {
	var receiver *ast.FieldList
	if fn, ok := root.(*ast.FuncDecl); ok {
		receiver = fn.Recv
	}
	ast.Inspect(root, func(n ast.Node) bool {
		if list, ok := n.(*ast.FieldList); ok && list == receiver {
			return false
		}
		if id, ok := n.(*ast.Ident); ok {
			if obj := info.Uses[id]; obj != nil && !own[obj] {
				used[obj] = true
			}
		}
		return true
	})
}

// usesIota reports whether a constant block numbers its members, which makes
// an unused one a placeholder rather than dead code.
func usesIota(info *types.Info, decl *ast.GenDecl) bool {
	found := false
	ast.Inspect(decl, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && info.Uses[id] == types.Universe.Lookup("iota") {
			found = true
		}
		return !found
	})
	return found
}

// hasEffects reports whether evaluating any of values does more than yield a
// value.
func hasEffects(info *types.Info, values []ast.Expr) bool {
	found := false
	for _, v := range values {
		ast.Inspect(v, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				found = found || !info.Types[n.Fun].IsType()
			case *ast.UnaryExpr:
				found = found || n.Op == token.ARROW
			case *ast.FuncLit:
				return false
			}
			return !found
		})
	}
	return found
}

// specRemoval returns the source deleting spec takes, or invalid positions if
// it cannot be deleted without changing anything else.
func specRemoval(pass *goanalysis.Pass, decl *ast.GenDecl, spec ast.Spec) (from, to token.Pos) {
	var doc *ast.CommentGroup
	switch s := spec.(type) {
	case *ast.TypeSpec:
		doc = s.Doc
	case *ast.ValueSpec:
		if len(s.Names) != 1 || hasEffects(pass.TypesInfo, s.Values) {
			return token.NoPos, token.NoPos
		}
		doc = s.Doc
	}
	switch {
	case len(decl.Specs) == 1:
		return deletionRange(pass, decl, decl.Doc)
	// A constant may repeat the expression of the one before it.
	case decl.Tok == token.CONST:
		return token.NoPos, token.NoPos
	}
	return deletionRange(pass, spec, doc)
}

// declaredNames returns the names spec declares.
func declaredNames(spec ast.Spec) []*ast.Ident {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return []*ast.Ident{s.Name}
	case *ast.ValueSpec:
		return s.Names
	}
	return nil
}

// reportUnusedSpecs flags the constants, variables and types of decl that
// nothing refers to.
func reportUnusedSpecs(pass *goanalysis.Pass, decls funcDecls, used map[types.Object]bool, decl *ast.GenDecl) {
	if decl.Tok == token.IMPORT || (decl.Tok == token.CONST && usesIota(pass.TypesInfo, decl)) {
		return
	}
	for _, spec := range decl.Specs {
		for _, name := range declaredNames(spec) {
			obj := pass.TypesInfo.Defs[name]
			if obj == nil || name.IsExported() || name.Name == "_" || used[obj] || decls.externalNames[name.Name] {
				continue
			}
			from, to := specRemoval(pass, decl, spec)
			reportUnused(pass, decl.Tok.String(), name, from, to)
		}
	}
}

func runUnusedFunc(pass *goanalysis.Pass) (any, error) {
	// Assembly can refer to any declaration.
	if slices.ContainsFunc(pass.OtherFiles, func(f string) bool { return strings.EqualFold(filepath.Ext(f), ".s") }) {
		return nil, nil
	}
	decls := collectFuncDecls(pass)
	used := usedOutside(pass)
	usedByOthers := usedFuncs(pass)

	for _, f := range pass.Files {
		if ast.IsGenerated(f) {
			continue
		}
		for _, decl := range f.Decls {
			switch decl := decl.(type) {
			case *ast.GenDecl:
				reportUnusedSpecs(pass, decls, used, decl)
			case *ast.FuncDecl:
				obj := decls.candidate(pass, decl)
				if obj == nil || usedByOthers[obj] {
					continue
				}
				from, to := deletionRange(pass, decl, decl.Doc)
				reportUnused(pass, funcKind(decl), decl.Name, from, to)
			}
		}
	}
	return nil, nil
}
