package langfeat

import (
	"cmp"
	"go/ast"
	"go/token"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/check"
)

// FoldingKind categorizes a FoldingRangeInfo, independent of any LSP
// protocol type.
type FoldingKind int

// Kinds a FoldingRangeInfo can have.
const (
	FoldRegion FoldingKind = iota
	FoldComment
	FoldImports
)

// FoldingRangeInfo is one foldable region of a file.
type FoldingRangeInfo struct {
	Range Range
	Kind  FoldingKind
}

// FoldingOption adjusts what FoldingRanges returns.
type FoldingOption func(*folder)

// LineFoldingOnly is for a client that can fold only whole lines: a bracketed
// range then ends on the line before the closing bracket, which stays shown.
func LineFoldingOnly() FoldingOption {
	return func(f *folder) { f.linesOnly = true }
}

// folder collects the foldable regions of one file.
type folder struct {
	tf        *token.File
	linesOnly bool
	out       []FoldingRangeInfo
}

// FoldingRanges returns every foldable region in file, by gopls's rules: what
// is between the braces or parentheses of blocks, composite literals, calls,
// field lists and grouped declarations, the statements of case clauses, raw
// string literals and comment groups, sorted by where each starts.
func FoldingRanges(cp *check.CheckedPackage, file string, opts ...FoldingOption) ([]FoldingRangeInfo, error) {
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}

	f := &folder{tf: tf}
	for _, opt := range opts {
		opt(f)
	}
	f.comments(astFile.Comments)
	ast.Inspect(astFile, func(n ast.Node) bool {
		f.node(n)
		return true
	})

	slices.SortStableFunc(f.out, func(a, b FoldingRangeInfo) int {
		return cmp.Compare(a.Range.StartOffset, b.Range.StartOffset)
	})
	return f.out, nil
}

// node adds n's foldable range, if it has one.
func (f *folder) node(n ast.Node) {
	switch n := n.(type) {
	case *ast.BlockStmt:
		f.bracketed(n.Lbrace, n.Rbrace, FoldRegion)
	case *ast.CaseClause:
		f.span(n.Colon+1, n.End(), FoldRegion)
	case *ast.CommClause:
		f.span(n.Colon+1, n.End(), FoldRegion)
	case *ast.CallExpr:
		f.bracketed(n.Lparen, n.Rparen, FoldRegion)
	case *ast.FieldList:
		f.bracketed(n.Opening, n.Closing, FoldRegion)
	case *ast.CompositeLit:
		f.bracketed(n.Lbrace, n.Rbrace, FoldRegion)
	case *ast.GenDecl:
		kind := FoldRegion
		if n.Tok == token.IMPORT {
			kind = FoldImports
		}
		f.bracketed(n.Lparen, n.Rparen, kind)
	case *ast.BasicLit:
		if n.Kind == token.STRING && strings.HasPrefix(n.Value, "`") {
			f.span(n.Pos(), n.End(), FoldRegion)
		}
	}
}

// bracketed adds what the brackets at open and closing enclose.
func (f *folder) bracketed(open, closing token.Pos, kind FoldingKind) {
	if !open.IsValid() || !closing.IsValid() || open+1 == closing {
		return
	}
	end := closing
	if f.linesOnly {
		// The end of the line before the closing bracket's.
		end = f.tf.LineStart(f.line(closing)) - 1
		if end <= open {
			return
		}
	}
	f.span(open+1, end, kind)
}

// line returns pos's line in the file itself, which a //line directive does
// not move.
func (f *folder) line(pos token.Pos) int {
	return f.tf.PositionFor(pos, false).Line
}

// span adds [start, end), unless there is nothing in it to hide.
func (f *folder) span(start, end token.Pos, kind FoldingKind) {
	if !start.IsValid() || !end.IsValid() || start == end {
		return
	}
	if f.linesOnly && f.line(start) == f.line(end) {
		return
	}
	// A broken file's positions can reach past it.
	if int(end) > f.tf.Base()+f.tf.Size() {
		return
	}
	f.out = append(f.out, FoldingRangeInfo{Range: rangeOf(f.tf, start, end), Kind: kind})
}

// comments adds one range for each comment group of several lines, from the
// end of its first line.
func (f *folder) comments(groups []*ast.CommentGroup) {
	for _, group := range groups {
		if f.line(group.Pos()) == f.line(group.End()) {
			continue
		}
		first := group.List[0]
		line, _, _ := strings.Cut(first.Text, "\n")
		start := first.Pos() + token.Pos(len(line))
		f.out = append(f.out, FoldingRangeInfo{Range: rangeOf(f.tf, start, group.End()), Kind: FoldComment})
	}
}
