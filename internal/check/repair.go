package check

import (
	"go/scanner"
	"go/token"
	"slices"

	"github.com/sivchari/golance/internal/overlay"
)

// RepairSelectors returns src with "_" after every "." that no name follows,
// as is the case while a selector is being typed, or src itself if there is
// none.
//
// The parser takes whatever does follow for the name, a "}" or the "func" of
// the next declaration, and loses the declarations after it. gopls repairs
// such selectors too. Valid Go is returned unchanged; repaired Go no longer
// has its columns after an inserted "_" on that line.
func RepairSelectors(src []byte) []byte {
	return repairSelectors(src, true)
}

// repairSelectors is RepairSelectors, keeping a keyword that follows on the
// same line a statement of its own only if separate is set: gopls does not,
// which shows in the columns after it.
func repairSelectors(src []byte, separate bool) []byte {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)

	var out []byte
	from := 0
	for dot := -1; ; {
		pos, tok, _ := s.Scan()
		// An import may follow "." with its path, a type assertion with "(".
		if dot >= 0 && tok != token.IDENT && tok != token.LPAREN && tok != token.STRING {
			out = append(append(out, src[from:dot]...), '_')
			// A keyword on the same line starts what the selector was typed
			// in front of.
			if separate && tok.IsKeyword() && file.Line(pos) == file.Line(file.Pos(dot)) {
				out = append(out, ';')
			}
			from = dot
		}
		if tok == token.EOF {
			break
		}
		dot = -1
		if tok == token.PERIOD {
			dot = file.Offset(pos) + 1
		}
	}
	if out == nil {
		return src
	}
	return slices.Concat(out, src[from:])
}

// syntaxDiag is the Diag of the syntax error e, at the line and column gopls
// gives it: those its offset has in the source gopls repaired, where a "_"
// inserted before it puts it one byte earlier than it is in the file.
func syntaxDiag(reader overlay.FileReader, e *scanner.Error) (Diag, bool) {
	if src, err := reader.ReadFile(e.Pos.Filename); err == nil {
		reader = content(repairSelectors(src, false))
	}
	d, ok := spanDiag(reader, e.Pos, e.Pos, e.Msg, SeverityError)
	d.Source = SourceSyntax
	return d, ok
}

// content reads as one file's content whatever it is asked for.
type content []byte

// ReadFile implements overlay.FileReader.
func (c content) ReadFile(string) ([]byte, error) { return c, nil }
