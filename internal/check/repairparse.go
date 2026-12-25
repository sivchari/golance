package check

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
)

// parseRepaired parses data, a file the parser reports syntax errors in, with
// its unfinished selectors repaired (see RepairSelectors), into a file at
// token base base+1. The positions of the result are those of data. ok is
// false if there is nothing to repair.
//
// The "_" standing for a name not typed yet is right after its ".", one byte
// wide, although data holds no such byte.
func parseRepaired(base int, path string, data []byte) (file *ast.File, tok *token.File, ok bool) {
	// A line directive is recorded in the file parsed, not in the one made
	// for the result.
	if bytes.Contains(data, []byte("//line ")) || bytes.Contains(data, []byte("/*line ")) {
		return nil, nil, false
	}
	repaired := RepairSelectors(data)
	if bytes.Equal(repaired, data) {
		return nil, nil, false
	}
	parsed := token.NewFileSet()
	// The errors told are those of data as it is.
	file, _ = parser.ParseFile(parsed, path, repaired, parseMode)
	if file == nil || !file.FileStart.IsValid() {
		return nil, nil, false
	}
	from := parsed.File(file.FileStart)

	fset := token.NewFileSet()
	fset.AddFile("", base, 0)
	tok = fset.AddFile(path, -1, len(data))
	tok.SetLinesForContent(data)

	inserted := insertedAt(data, repaired)
	shiftPositions(file, func(p token.Pos) token.Pos {
		offset := from.Offset(p)
		before, _ := slices.BinarySearch(inserted, offset)
		return tok.Pos(min(offset-before, len(data)))
	})
	return file, tok, true
}

// insertedAt returns the offsets in repaired of the bytes it has beyond those
// of data, which it holds all of, in order.
func insertedAt(data, repaired []byte) []int {
	var out []int
	i := 0
	for at, b := range repaired {
		if i < len(data) && data[i] == b {
			i++
			continue
		}
		out = append(out, at)
	}
	return out
}

// shiftPositions replaces every position of file, those of comments included,
// by what shift returns for it.
func shiftPositions(file *ast.File, shift func(token.Pos) token.Pos) {
	position := reflect.TypeFor[token.Pos]()
	move := func(n ast.Node) {
		v := reflect.ValueOf(n).Elem()
		for i := range v.NumField() {
			if field := v.Field(i); field.Type() == position && field.Int() != 0 {
				field.SetInt(int64(shift(token.Pos(field.Int()))))
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		// Comments are moved below, each once: the walk reaches only those
		// documenting a node.
		if _, comments := n.(*ast.CommentGroup); comments || n == nil {
			return false
		}
		move(n)
		return true
	})
	for _, group := range file.Comments {
		for _, c := range group.List {
			move(c)
		}
	}
}
