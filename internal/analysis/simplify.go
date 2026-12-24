package analysis

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	goanalysis "golang.org/x/tools/go/analysis"
)

// This file holds golance's own analyzers for code that can be written
// shorter or more directly.

var simplifyrangeAnalyzer = &goanalysis.Analyzer{
	Name: nameSimplifyRange,
	Doc:  "check for blank identifiers a range statement can omit",
	URL:  goplsAnalysisDocs + nameSimplifyRange,
	Run:  runSimplifyRange,
}

var simplifysliceAnalyzer = &goanalysis.Analyzer{
	Name: nameSimplifySlice,
	Doc:  "check for slice bounds that restate the default",
	URL:  goplsAnalysisDocs + nameSimplifySlice,
	Run:  runSimplifySlice,
}

var simplifycompositelitAnalyzer = &goanalysis.Analyzer{
	Name: nameSimplifyCompositeLit,
	Doc:  "check for element types a composite literal can omit",
	URL:  goplsAnalysisDocs + nameSimplifyCompositeLit,
	Run:  runSimplifyCompositeLit,
}

var maprangeAnalyzer = &goanalysis.Analyzer{
	Name: nameMapRange,
	Doc:  "check for ranging over maps.Keys or maps.Values instead of the map",
	URL:  goplsAnalysisDocs + nameMapRange,
	Run:  runMapRange,
}

// inspectSources visits every node of the hand-written files of pass.
func inspectSources(pass *goanalysis.Pass, visit func(*ast.File, ast.Node)) {
	for _, f := range pass.Files {
		if ast.IsGenerated(f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if n != nil {
				visit(f, n)
			}
			return true
		})
	}
}

func isBlank(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "_"
}

// report emits a diagnostic over [pos, end) with a single one-edit fix.
func report(pass *goanalysis.Pass, pos, end token.Pos, message, fix string, edit goanalysis.TextEdit) {
	pass.Report(goanalysis.Diagnostic{
		Pos:     pos,
		End:     end,
		Message: message,
		SuggestedFixes: []goanalysis.SuggestedFix{
			{Message: fix, TextEdits: []goanalysis.TextEdit{edit}},
		},
	})
}

func runSimplifyRange(pass *goanalysis.Pass) (any, error) {
	inspectSources(pass, func(_ *ast.File, n ast.Node) {
		rs, ok := n.(*ast.RangeStmt)
		if !ok || rs.Key == nil {
			return
		}
		var from, to token.Pos
		switch {
		case isBlank(rs.Key) && (rs.Value == nil || isBlank(rs.Value)):
			// Nothing is assigned, so the whole left side and the
			// assignment token go. ":=" with only blanks does not compile.
			if rs.Tok != token.ASSIGN {
				return
			}
			from, to = rs.Key.Pos(), rs.Range
		case rs.Value != nil && isBlank(rs.Value):
			from, to = rs.Key.End(), rs.Value.End()
		default:
			return
		}
		pos := from
		if rs.Value != nil && from == rs.Key.End() {
			pos = rs.Value.Pos()
		}
		report(pass, pos, to, "simplify range expression", "Remove the blank identifier",
			goanalysis.TextEdit{Pos: from, End: to})
	})
	return nil, nil
}

func hasDotImport(f *ast.File) bool {
	return slices.ContainsFunc(f.Imports, func(s *ast.ImportSpec) bool {
		return s.Name != nil && s.Name.Name == "."
	})
}

// lenOperand returns x if e is len(x) with len being the built-in.
func lenOperand(info *types.Info, e ast.Expr) *ast.Ident {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || call.Ellipsis.IsValid() {
		return nil
	}
	fun, ok := call.Fun.(*ast.Ident)
	if !ok || info.Uses[fun] != types.Universe.Lookup("len") {
		return nil
	}
	arg, _ := call.Args[0].(*ast.Ident)
	return arg
}

func runSimplifySlice(pass *goanalysis.Pass) (any, error) {
	info := pass.TypesInfo
	inspectSources(pass, func(f *ast.File, n ast.Node) {
		s, ok := n.(*ast.SliceExpr)
		if !ok || s.Slice3 || s.High == nil || hasDotImport(f) {
			return
		}
		// Only a plain variable is safe: another operand might have side
		// effects, which dropping one of its two evaluations would change.
		x, ok := s.X.(*ast.Ident)
		if !ok {
			return
		}
		arg := lenOperand(info, s.High)
		if arg == nil || info.Uses[arg] == nil || info.Uses[arg] != info.Uses[x] {
			return
		}
		report(pass, s.High.Pos(), s.High.End(), fmt.Sprintf("unneeded: len(%s)", x.Name),
			"Remove the upper bound", goanalysis.TextEdit{Pos: s.High.Pos(), End: s.High.End()})
	})
	return nil, nil
}

// literalTypes returns the key and element types of an array, slice or map
// type. key is nil unless t is a map.
func literalTypes(t types.Type) (key, elem types.Type) {
	switch u := t.Underlying().(type) {
	case *types.Array:
		return nil, u.Elem()
	case *types.Slice:
		return nil, u.Elem()
	case *types.Map:
		return u.Key(), u.Elem()
	}
	return nil, nil
}

func runSimplifyCompositeLit(pass *goanalysis.Pass) (any, error) {
	info := pass.TypesInfo
	check := func(x ast.Expr, want types.Type) {
		if want == nil {
			return
		}
		from := x.Pos()
		if addr, ok := x.(*ast.UnaryExpr); ok && addr.Op == token.AND {
			ptr, isPtr := types.Unalias(want).(*types.Pointer)
			if !isPtr {
				return
			}
			x, want = addr.X, ptr.Elem()
		} else if _, isPtr := want.Underlying().(*types.Pointer); isPtr {
			return
		}
		lit, ok := x.(*ast.CompositeLit)
		if !ok || lit.Type == nil {
			return
		}
		if t := info.TypeOf(lit); t == nil || !types.Identical(t, want) {
			return
		}
		report(pass, from, lit.Lbrace, "redundant type from array, slice, or map composite literal",
			"Remove the redundant type", goanalysis.TextEdit{Pos: from, End: lit.Lbrace})
	}
	inspectSources(pass, func(_ *ast.File, n ast.Node) {
		outer, ok := n.(*ast.CompositeLit)
		if !ok {
			return
		}
		t := info.TypeOf(outer)
		if t == nil {
			return
		}
		// A literal elided inside a []*T literal has type *T.
		if p, ok := t.Underlying().(*types.Pointer); ok {
			t = p.Elem()
		}
		key, elem := literalTypes(t)
		for _, e := range outer.Elts {
			if kv, ok := e.(*ast.KeyValueExpr); ok {
				check(kv.Key, key)
				e = kv.Value
			}
			check(e, elem)
		}
	})
	return nil, nil
}

// packageFunc returns the package-level function a call names, if any.
func packageFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	default:
		return nil
	}
	f, ok := info.Uses[id].(*types.Func)
	if !ok || f.Pkg() == nil || f.Signature().Recv() != nil {
		return nil
	}
	return f
}

func runMapRange(pass *goanalysis.Pass) (any, error) {
	info := pass.TypesInfo
	inspectSources(pass, func(_ *ast.File, n ast.Node) {
		rs, ok := n.(*ast.RangeStmt)
		if !ok || rs.Value != nil {
			return
		}
		call, ok := rs.X.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return
		}
		f := packageFunc(info, call)
		if f == nil || f.Pkg().Path() != "maps" || (f.Name() != "Keys" && f.Name() != "Values") {
			return
		}
		// Keep the operand's own text by deleting around it.
		arg := call.Args[0]
		edits := []goanalysis.TextEdit{
			{Pos: call.Pos(), End: arg.Pos()},
			{Pos: arg.End(), End: call.End()},
		}
		if f.Name() == "Values" && rs.Key != nil {
			edits = append(edits, goanalysis.TextEdit{Pos: rs.Key.Pos(), End: rs.Key.Pos(), NewText: []byte("_, ")})
		}
		pass.Report(goanalysis.Diagnostic{
			Pos:            call.Pos(),
			End:            call.End(),
			Message:        "unnecessary and inefficient call of maps." + f.Name(),
			SuggestedFixes: []goanalysis.SuggestedFix{{Message: "Range over the map", TextEdits: edits}},
		})
	})
	return nil, nil
}
