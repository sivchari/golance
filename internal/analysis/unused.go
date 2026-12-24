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

// This file holds golance's own analyzers for unexported functions and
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
	Doc:  "check for unexported functions and methods that are never used",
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
				report(pass, name.Pos(), name.End(), "unused parameter: "+name.Name, "Rename to _",
					goanalysis.TextEdit{Pos: name.Pos(), End: name.End(), NewText: []byte("_")})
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

// declRange returns the bytes to delete to remove fn: its doc comment, the
// declaration and the blank space after it.
func declRange(pass *goanalysis.Pass, fn *ast.FuncDecl) (from, to token.Pos) {
	from, to = fn.Pos(), fn.End()
	if fn.Doc != nil {
		from = fn.Doc.Pos()
	}
	tf := pass.Fset.File(fn.Pos())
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

func runUnusedFunc(pass *goanalysis.Pass) (any, error) {
	// Assembly can refer to any function.
	if slices.ContainsFunc(pass.OtherFiles, func(f string) bool { return strings.EqualFold(filepath.Ext(f), ".s") }) {
		return nil, nil
	}
	decls := collectFuncDecls(pass)
	used := usedFuncs(pass)

	inspectSources(pass, func(_ *ast.File, n ast.Node) {
		fn, ok := n.(*ast.FuncDecl)
		if !ok {
			return
		}
		obj := decls.candidate(pass, fn)
		if obj == nil || used[obj] {
			return
		}
		kind := "function"
		if fn.Recv != nil {
			kind = "method"
		}
		from, to := declRange(pass, fn)
		report(pass, fn.Name.Pos(), fn.Name.End(), fmt.Sprintf("%s %q is unused", kind, fn.Name.Name),
			fmt.Sprintf("Delete %s %q", kind, fn.Name.Name), goanalysis.TextEdit{Pos: from, End: to})
	})
	return nil, nil
}
