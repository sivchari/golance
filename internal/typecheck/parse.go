package typecheck

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"slices"
)

// ParseDependency is [parser.ParseFile] for the source of a dependency, which
// may be written for a newer Go than this parser: a function body it cannot
// read is left empty, so that the declarations around it are not lost with it.
// Positions are those of src, and so is the error. A nil src is read from
// filename, which fails with a nil file if it cannot be read.
func ParseDependency(fset *token.FileSet, filename string, src []byte, mode parser.Mode) (*ast.File, error) {
	if src == nil {
		var err error
		if src, err = os.ReadFile(filepath.Clean(filename)); err != nil {
			return nil, err
		}
	}
	mode |= parser.AllErrors
	f, err := parser.ParseFile(fset, filename, src, mode)
	if err == nil {
		return f, nil
	}

	// One body at a time: what the parser reports after the first one it
	// loses its place in need not be an error of its own.
	bodies := funcBodies(src)
	emptied := slices.Clone(src)
	for remaining := err; ; {
		i := brokenBody(remaining, bodies)
		if i < 0 {
			break
		}
		for at := bodies[i].open + 1; at < bodies[i].close; at++ {
			if emptied[at] != '\n' {
				emptied[at] = ' '
			}
		}
		bodies = slices.Delete(bodies, i, i+1)
		_, remaining = parser.ParseFile(token.NewFileSet(), filename, emptied, mode)
	}
	fset.RemoveFile(fset.File(f.FileStart))
	f, _ = parser.ParseFile(fset, filename, emptied, mode)
	return f, err
}

// body is the offsets of the braces around a function body.
type body struct{ open, close int }

// brokenBody returns the index in bodies of the one holding the first of
// err's positions that any of them holds, or -1.
func brokenBody(err error, bodies []body) int {
	list, _ := errors.AsType[scanner.ErrorList](err)
	for _, e := range list {
		for i, b := range bodies {
			if e.Pos.Offset > b.open && e.Pos.Offset <= b.close {
				return i
			}
		}
	}
	return -1
}

// funcBodies returns the bodies of the top-level functions of src: the last
// bracketed group of each func declaration. It reads tokens only, so syntax no
// parser knows does not mislead it while its brackets match.
func funcBodies(src []byte) []body {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)

	var bodies []body
	var last body
	var depth int
	var inFunc bool
	for prev := token.SEMICOLON; ; {
		pos, tok, _ := s.Scan()
		switch tok {
		case token.EOF:
			return bodies
		case token.FUNC:
			inFunc = inFunc || depth == 0 && prev == token.SEMICOLON
		case token.LPAREN, token.LBRACK, token.LBRACE:
			if depth == 0 {
				last.open = file.Offset(pos)
			}
			depth++
		case token.RPAREN, token.RBRACK, token.RBRACE:
			depth--
			if depth == 0 {
				last.close = file.Offset(pos)
			}
		case token.SEMICOLON:
			// One inside brackets does not end the declaration.
			if depth == 0 {
				if inFunc {
					bodies = append(bodies, last)
				}
				inFunc, last = false, body{}
			}
		}
		prev = tok
	}
}
