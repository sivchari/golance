package analysis

import (
	"go/ast"
	"go/types"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

var recursiveiterAnalyzer = &goanalysis.Analyzer{
	Name:     nameRecursiveIter,
	Doc:      "check for inefficient recursive iterators",
	URL:      goplsAnalysisDocs + nameRecursiveIter,
	Requires: []*goanalysis.Analyzer{inspect.Analyzer},
	Run:      runRecursiveIter,
}

func runRecursiveIter(pass *goanalysis.Pass) (any, error) {
	in, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, errNoInspector
	}
	for c := range in.Root().Preorder((*ast.FuncDecl)(nil)) {
		decl, ok := c.Node().(*ast.FuncDecl)
		if !ok || decl.Body == nil {
			continue
		}
		fn, ok := pass.TypesInfo.Defs[decl.Name].(*types.Func)
		if !ok || !returnsIterator(fn) {
			continue
		}
		for _, lit := range returnedLiterals(decl.Body) {
			reportRecursiveRanges(pass, fn, lit)
		}
	}
	return nil, nil
}

// returnsIterator reports whether fn's only result is an iter.Seq or
// iter.Seq2.
func returnsIterator(fn *types.Func) bool {
	results := fn.Signature().Results()
	if results.Len() != 1 {
		return false
	}
	named, ok := results.At(0).Type().(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "iter" && (obj.Name() == "Seq" || obj.Name() == "Seq2")
}

// returnedLiterals returns the function literals body returns directly.
func returnedLiterals(body *ast.BlockStmt) []*ast.FuncLit {
	var out []*ast.FuncLit
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(n.Results) == 1 {
				if lit, ok := ast.Unparen(n.Results[0]).(*ast.FuncLit); ok {
					out = append(out, lit)
				}
			}
		}
		return true
	})
	return out
}

func reportRecursiveRanges(pass *goanalysis.Pass, fn *types.Func, lit *ast.FuncLit) {
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		loop, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		call, ok := ast.Unparen(loop.X).(*ast.CallExpr)
		if !ok {
			return true
		}
		if callee, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func); ok && callee.Origin() == fn {
			pass.Report(goanalysis.Diagnostic{Pos: loop.Range, End: call.End(), Message: "inefficient recursion in iterator " + fn.Name()})
		}
		return true
	})
}
