package analysis

import (
	"go/ast"
	"go/token"
	"go/types"

	goanalysis "golang.org/x/tools/go/analysis"
)

var infertypeargsAnalyzer = &goanalysis.Analyzer{
	Name: nameInferTypeArgs,
	Doc:  "check for explicit type arguments the compiler would infer",
	URL:  goplsAnalysisDocs + nameInferTypeArgs,
	Run:  runInferTypeArgs,
}

// instantiation is a call with explicit type arguments.
type instantiation struct {
	call           *ast.CallExpr
	base           ast.Expr
	name           *ast.Ident
	indices        []ast.Expr
	lbrack, rbrack token.Pos
}

func explicitInstantiation(info *types.Info, n ast.Node) (instantiation, bool) {
	in := instantiation{}
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return in, false
	}
	in.call = call
	switch x := call.Fun.(type) {
	case *ast.IndexExpr:
		in.base, in.indices, in.lbrack, in.rbrack = x.X, []ast.Expr{x.Index}, x.Lbrack, x.Rbrack
	case *ast.IndexListExpr:
		in.base, in.indices, in.lbrack, in.rbrack = x.X, x.Indices, x.Lbrack, x.Rbrack
	default:
		return in, false
	}
	switch x := in.base.(type) {
	case *ast.Ident:
		in.name = x
	case *ast.SelectorExpr:
		in.name = x.Sel
	default:
		return in, false
	}
	_, isFunc := info.Uses[in.name].(*types.Func)
	return in, isFunc
}

// infers reports whether the call still instantiates to want with only the
// first keep type arguments written.
func (in *instantiation) infers(pass *goanalysis.Pass, keep int, want *types.TypeList) bool {
	trimmed := *in.call
	switch keep {
	case 0:
		trimmed.Fun = in.base
	case 1:
		trimmed.Fun = &ast.IndexExpr{X: in.base, Lbrack: in.lbrack, Index: in.indices[0], Rbrack: in.rbrack}
	default:
		trimmed.Fun = &ast.IndexListExpr{X: in.base, Lbrack: in.lbrack, Indices: in.indices[:keep], Rbrack: in.rbrack}
	}
	info := &types.Info{Instances: make(map[*ast.Ident]types.Instance)}
	if err := types.CheckExpr(pass.Fset, pass.Pkg, in.call.Pos(), &trimmed, info); err != nil {
		return false
	}
	got := info.Instances[in.name].TypeArgs
	if got == nil || got.Len() != want.Len() {
		return false
	}
	for i := range got.Len() {
		if !types.Identical(got.At(i), want.At(i)) {
			return false
		}
	}
	return true
}

func runInferTypeArgs(pass *goanalysis.Pass) (any, error) {
	inspectSources(pass, func(_ *ast.File, n ast.Node) {
		in, ok := explicitInstantiation(pass.TypesInfo, n)
		if !ok {
			return
		}
		want := pass.TypesInfo.Instances[in.name].TypeArgs
		if want == nil {
			return
		}
		for keep := range in.indices {
			if !in.infers(pass, keep, want) {
				continue
			}
			from, to := in.lbrack, in.rbrack+1
			if keep > 0 {
				from, to = in.indices[keep-1].End(), in.indices[len(in.indices)-1].End()
			}
			report(pass, from, to, "unnecessary type arguments", "Remove the type arguments",
				goanalysis.TextEdit{Pos: from, End: to})
			return
		}
	})
	return nil, nil
}
