package analysis

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"

	goanalysis "golang.org/x/tools/go/analysis"
)

// This file holds golance's own analyzers that attach a fix to a type error.
// Their diagnostics repeat the error's message, so a client can merge the two.
//
// gopls's other such analyzers, fillreturns and unusedvariable, add nothing
// but fixes, which golance offers as code actions of the type error itself.

var nonewvarsAnalyzer = &goanalysis.Analyzer{
	Name:             nameNoNewVars,
	Doc:              "suggest = where := declares nothing new",
	URL:              goplsAnalysisDocs + nameNoNewVars,
	Run:              runNoNewVars,
	RunDespiteErrors: true,
}

var noresultvaluesAnalyzer = &goanalysis.Analyzer{
	Name:             nameNoResultValues,
	Doc:              "suggest a bare return in functions without results",
	URL:              goplsAnalysisDocs + nameNoResultValues,
	Run:              runNoResultValues,
	RunDespiteErrors: true,
}

// nodePath returns the nodes of the file containing pos that enclose it,
// outermost first.
func nodePath(files []*ast.File, pos token.Pos) []ast.Node {
	var path []ast.Node
	for _, f := range files {
		if pos < f.FileStart || pos > f.FileEnd {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil || pos < n.Pos() || pos >= n.End() {
				return false
			}
			path = append(path, n)
			return true
		})
	}
	return path
}

func runNoNewVars(pass *goanalysis.Pass) (any, error) {
	for _, e := range pass.TypeErrors {
		if !strings.HasPrefix(e.Msg, "no new variables on left side of :=") {
			continue
		}
		for _, n := range nodePath(pass.Files, e.Pos) {
			var tokPos token.Pos
			switch s := n.(type) {
			case *ast.AssignStmt:
				if s.Tok == token.DEFINE {
					tokPos = s.TokPos
				}
			case *ast.RangeStmt:
				if s.Tok == token.DEFINE {
					tokPos = s.TokPos
				}
			}
			if tokPos.IsValid() {
				report(pass, e.Pos, token.NoPos, e.Msg, "Change ':=' to '='",
					goanalysis.TextEdit{Pos: tokPos, End: tokPos + token.Pos(len(":=")), NewText: []byte("=")})
				break
			}
		}
	}
	return nil, nil
}

// enclosingReturn returns the return statement in path and the signature of
// the function it returns from.
func enclosingReturn(path []ast.Node) (*ast.ReturnStmt, *ast.FuncType) {
	var (
		ret *ast.ReturnStmt
		sig *ast.FuncType
	)
	for _, n := range path {
		switch n := n.(type) {
		case *ast.FuncDecl:
			sig = n.Type
		case *ast.FuncLit:
			sig = n.Type
		case *ast.ReturnStmt:
			ret = n
			return ret, sig
		}
	}
	return nil, nil
}

// hasEffect reports whether evaluating e may do something that deleting e
// would lose. A conversion counts: it looks like a call here.
func hasEffect(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			found = true
		case *ast.UnaryExpr:
			found = found || n.Op == token.ARROW
		}
		return !found
	})
	return found
}

func runNoResultValues(pass *goanalysis.Pass) (any, error) {
	for _, e := range pass.TypeErrors {
		if !strings.HasPrefix(e.Msg, "too many return values") {
			continue
		}
		ret, sig := enclosingReturn(nodePath(pass.Files, e.Pos))
		if ret == nil || sig == nil || sig.Results.NumFields() > 0 || len(ret.Results) == 0 || slices.ContainsFunc(ret.Results, hasEffect) {
			continue
		}
		report(pass, e.Pos, token.NoPos, e.Msg, "Delete return values",
			goanalysis.TextEdit{Pos: ret.Return + token.Pos(len("return")), End: ret.End()})
	}
	return nil, nil
}
