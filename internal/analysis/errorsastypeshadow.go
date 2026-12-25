package analysis

import (
	"go/ast"
	"go/token"
	"go/types"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

var errorsastypeshadowAnalyzer = &goanalysis.Analyzer{
	Name:     nameErrorsAsTypeShadow,
	Doc:      "report shadowing of errors.AsType[T] in if/else chains",
	URL:      goplsAnalysisDocs + nameErrorsAsTypeShadow,
	Requires: []*goanalysis.Analyzer{inspect.Analyzer},
	Run:      runErrorsAsTypeShadow,
}

func runErrorsAsTypeShadow(pass *goanalysis.Pass) (any, error) {
	in, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, errNoInspector
	}
	// An if statement reports on everything under its "else", so an operand
	// several of them have in common is reported once.
	reported := make(map[*ast.Ident]bool)
	for c := range in.Root().Preorder((*ast.IfStmt)(nil)) {
		if stmt, ok := c.Node().(*ast.IfStmt); ok && stmt.Else != nil {
			if result := failedResult(pass.TypesInfo, stmt); result != nil {
				checkElse(pass, stmt.Else, result, reported)
			}
		}
	}
	return nil, nil
}

// failedResult returns the variable stmt's "else" branch is reached with the
// zero value in: the result of the errors.AsType call whose success is stmt's
// whole condition.
func failedResult(info *types.Info, stmt *ast.IfStmt) types.Object {
	assign, ok := stmt.Init.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 2 || len(assign.Rhs) != 1 || asTypeCall(info, assign.Rhs[0]) == nil {
		return nil
	}
	cond, ok := stmt.Cond.(*ast.Ident)
	if !ok || info.Uses[cond] == nil || info.Uses[cond] != assigned(info, assign.Lhs[1]) {
		return nil
	}
	return assigned(info, assign.Lhs[0])
}

// checkElse reports the calls under branch that look for an error type in
// result, unless branch gives result a value of its own.
func checkElse(pass *goanalysis.Pass, branch ast.Stmt, result types.Object, reported map[*ast.Ident]bool) {
	var operands []*ast.Ident
	reassigned := false
	ast.Inspect(branch, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && pass.TypesInfo.Uses[id] == result {
					reassigned = true
				}
			}
		case *ast.CallExpr:
			if call := asTypeCall(pass.TypesInfo, n); call != nil {
				if arg, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok && pass.TypesInfo.Uses[arg] == result {
					operands = append(operands, arg)
				}
			}
		}
		return true
	})
	if reassigned {
		return
	}
	for _, arg := range operands {
		if !reported[arg] {
			reported[arg] = true
			reportZeroOperand(pass, arg, result)
		}
	}
}

func reportZeroOperand(pass *goanalysis.Pass, arg *ast.Ident, obj types.Object) {
	pass.Report(goanalysis.Diagnostic{
		Pos:     arg.Pos(),
		End:     arg.End(),
		Message: arg.Name + " passed to AsType is the zero value of " + types.TypeString(obj.Type(), nil) + " from failed prior call to AsType",
		Related: []goanalysis.RelatedInformation{{
			Pos:     obj.Pos(),
			End:     obj.Pos() + token.Pos(len(obj.Name())),
			Message: "var " + obj.Name() + " declared here",
		}},
	})
}

// asTypeCall returns e as a call of errors.AsType, nil if it is not one.
func asTypeCall(info *types.Info, e ast.Expr) *ast.CallExpr {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil
	}
	fn, ok := typeutil.Callee(info, call).(*types.Func)
	if !ok || fn.FullName() != "errors.AsType" {
		return nil
	}
	return call
}

// assigned returns the variable an assignment's left side e names.
func assigned(info *types.Info, e ast.Expr) types.Object {
	id, ok := e.(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	return info.ObjectOf(id)
}
