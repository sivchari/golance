package analysis

import (
	"bytes"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

var writestringAnalyzer = &goanalysis.Analyzer{
	Name:     nameWriteString,
	Doc:      "detect inefficient string concatenation in uses of WriteString",
	URL:      "https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/writestring",
	Requires: []*goanalysis.Analyzer{inspect.Analyzer},
	Run:      runWriteString,
}

// stringWriters are the methods known to write the same bytes whether given
// a string whole or in parts. A file or a socket may not.
var stringWriters = []string{
	"(*bufio.Writer).WriteString",
	"(*bytes.Buffer).WriteString",
	"(*hash/maphash.Hash).WriteString",
	"(*strings.Builder).WriteString",
}

func runWriteString(pass *goanalysis.Pass) (any, error) {
	in, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, errNoInspector
	}
	for c := range in.Root().Preorder((*ast.CallExpr)(nil)) {
		call, ok := c.Node().(*ast.CallExpr)
		if !ok {
			continue
		}
		parts := concatenated(pass.TypesInfo, call)
		if parts == nil {
			continue
		}
		// A call whose results are used cannot be split.
		if _, ok := c.Parent().Node().(*ast.ExprStmt); !ok {
			continue
		}
		diag := goanalysis.Diagnostic{
			Pos:     call.Pos(),
			End:     call.End(),
			Message: "Inefficient string concatenation in call to WriteString",
		}
		if inStatementList(c.Parent()) {
			if fix, ok := splitWrite(pass, call, parts); ok {
				diag.SuggestedFixes = []goanalysis.SuggestedFix{fix}
			}
		}
		pass.Report(diag)
	}
	return nil, nil
}

// concatenated returns the operands of the concatenation call writes, nil if
// it is not a WriteString of one or if splitting it would call its receiver
// more than once.
func concatenated(info *types.Info, call *ast.CallExpr) []ast.Expr {
	if len(call.Args) != 1 {
		return nil
	}
	fn, ok := typeutil.Callee(info, call).(*types.Func)
	if !ok || fn.Name() != "WriteString" || !slices.Contains(stringWriters, fn.FullName()) {
		return nil
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || hasCall(sel.X) {
		return nil
	}
	sum, ok := call.Args[0].(*ast.BinaryExpr)
	if !ok || sum.Op != token.ADD || info.Types[sum].Value != nil {
		return nil
	}
	return operands(info, sum, nil)
}

// operands appends to out the operands e concatenates. A constant is one
// operand: the compiler has already joined it.
func operands(info *types.Info, e ast.Expr, out []ast.Expr) []ast.Expr {
	if info.Types[e].Value == nil {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return operands(info, x.X, out)
		case *ast.BinaryExpr:
			if x.Op == token.ADD {
				return operands(info, x.Y, operands(info, x.X, out))
			}
		}
	}
	return append(out, e)
}

// inStatementList reports whether the statement at c is one of a list, where
// several may take its place.
func inStatementList(c inspector.Cursor) bool {
	for {
		switch kind, _ := c.ParentEdge(); kind {
		case edge.BlockStmt_List, edge.CaseClause_Body, edge.CommClause_Body:
			return true
		case edge.LabeledStmt_Stmt:
			c = c.Parent()
		default:
			return false
		}
	}
}

// splitWrite returns the fix writing each of parts by itself. There is none
// if that would let an operand see what the earlier ones wrote, or lose a
// comment.
func splitWrite(pass *goanalysis.Pass, call *ast.CallExpr, parts []ast.Expr) (goanalysis.SuggestedFix, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || mentions(pass.TypesInfo, parts[1:], sel.X) {
		return goanalysis.SuggestedFix{}, false
	}
	file := pass.Fset.File(call.Pos())
	if file == nil || pass.ReadFile == nil {
		return goanalysis.SuggestedFix{}, false
	}
	content, err := pass.ReadFile(file.Name())
	if err != nil || file.Offset(call.End()) > len(content) {
		return goanalysis.SuggestedFix{}, false
	}
	text := func(pos, end token.Pos) string { return string(content[file.Offset(pos):file.Offset(end)]) }
	if strings.Contains(text(call.Pos(), call.End()), "//") || strings.Contains(text(call.Pos(), call.End()), "/*") {
		return goanalysis.SuggestedFix{}, false
	}

	separator := "; "
	start := file.Offset(call.Pos())
	line := content[bytes.LastIndexByte(content[:start], '\n')+1 : start]
	if len(bytes.TrimSpace(line)) == 0 {
		separator = "\n" + string(line)
	}
	method := text(sel.Pos(), sel.End())
	writes := make([]string, len(parts))
	for i, part := range parts {
		writes[i] = method + "(" + text(part.Pos(), part.End()) + ")"
	}
	return goanalysis.SuggestedFix{
		Message:   "Split into separate WriteString calls",
		TextEdits: []goanalysis.TextEdit{{Pos: call.Pos(), End: call.End(), NewText: []byte(strings.Join(writes, separator))}},
	}, true
}

func hasCall(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		_, ok := n.(*ast.CallExpr)
		found = found || ok
		return !found
	})
	return found
}

// mentions reports whether any of exprs refers to the variable receiver
// starts from.
func mentions(info *types.Info, exprs []ast.Expr, receiver ast.Expr) bool {
	var root types.Object
	ast.Inspect(receiver, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && root == nil {
			root = info.Uses[id]
		}
		return root == nil
	})
	found := false
	for _, e := range exprs {
		ast.Inspect(e, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && root != nil && info.Uses[id] == root {
				found = true
			}
			return !found
		})
	}
	return found
}
