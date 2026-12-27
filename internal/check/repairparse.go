package check

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
)

// ParseRepaired parses src as [parser.ParseFile] does, adding one file of
// src's size to fset, and reads it with its unfinished selectors repaired (see
// RepairSelectors), as gopls does. The positions of the result are those of
// src, and the error is that of src as it is. The "_" standing for a name not
// typed yet is right after its ".", one byte wide, although src holds no such
// byte.
//
// It is the one place a repaired file is read where positions matter.
func ParseRepaired(fset *token.FileSet, path string, src []byte, mode parser.Mode) (*ast.File, error) {
	file, err := parser.ParseFile(fset, path, src, mode)
	if err == nil || file == nil || !file.FileStart.IsValid() {
		return file, err
	}
	repaired := RepairSelectors(src)
	if bytes.Equal(repaired, src) {
		return file, err
	}
	parsed := token.NewFileSet()
	again, _ := parser.ParseFile(parsed, path, repaired, mode)
	if again == nil || !again.FileStart.IsValid() {
		return file, err
	}
	// The file of the first parse, with the line directives it recorded, is
	// the one the positions of src belong to. A parse that gave up early has
	// not seen all its lines.
	tok := fset.File(file.FileStart)
	tok.SetLinesForContent(src)

	from := parsed.File(again.FileStart)
	inserted := insertedAt(src, repaired)
	shiftPositions(again, func(p token.Pos) token.Pos {
		offset := from.Offset(p)
		before, _ := slices.BinarySearch(inserted, offset)
		return tok.Pos(min(offset-before, len(src)))
	})
	return again, err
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
