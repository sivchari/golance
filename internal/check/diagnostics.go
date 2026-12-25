package check

import (
	"go/scanner"
	"go/token"
	"go/types"
	"strings"

	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// Severity is a diagnostic's severity, independent of any LSP protocol
// type: converting to protocol.DiagnosticSeverity is the langfeat layer's
// job.
type Severity int

// Severity levels a Diag can have. Parse and type errors are all errors, as
// the compiler and gopls have it, including those go/types calls soft.
const (
	SeverityError Severity = iota
	SeverityWarning
)

// The sources a Diag can name, as gopls names them.
const (
	SourceSyntax   = "syntax"
	SourceCompiler = "compiler"
)

// Diag is one parse or type-checking diagnostic, with positions already
// converted to UTF-16 (0-origin), the coordinate system LSP uses.
type Diag struct {
	File      string
	StartLine uint32
	StartCol  uint32
	EndLine   uint32
	EndCol    uint32
	Message   string
	Severity  Severity
	// Source is SourceSyntax for a parse error, which no dependency can
	// cause, and SourceCompiler for a type error.
	Source string
	// Code names a type error's go/types error code, such as
	// "UndeclaredName", and is "" if there is none.
	Code string
	// Unnecessary marks code that can be deleted, which editors fade out.
	Unnecessary bool
	// Rule marks a finding about an import that follows from the import graph,
	// not from what an import resolved to. It is beside Unnecessary so that a
	// Diag stays small enough to range over by value.
	Rule bool `json:",omitempty"`
	// Related lists the other locations a type error is about.
	Related []Related
}

// Related is another location a diagnostic is about.
type Related struct {
	File      string
	StartLine uint32
	StartCol  uint32
	EndLine   uint32
	EndCol    uint32
	Message   string
}

// Diagnostics converts cp's parse and type errors into Diags, reading
// through reader (overlay-aware) to resolve byte offsets to UTF-16
// positions. A position that cannot be resolved (e.g. its file is no longer
// readable) is dropped rather than reported with a wrong location.
//
// A file with a syntax error gets its first one only, and none of its type
// errors: what follows usually comes from that one error. A type error about
// an operand without a type is left out (see [typecheck.OfUntyped]): where C
// is involved, the code may well compile.
func Diagnostics(cp *CheckedPackage, reader overlay.FileReader) []Diag {
	// The content cp was checked against is the only one its positions are
	// valid for; an edit may already have replaced it in reader.
	reader = checkedReader{cp: cp, fallback: reader}
	var out []Diag
	// An overlay or a disk read hands out a copy per call.
	reader = &readOnce{reader: reader, files: make(map[string]readResult)}
	unparsed := make(map[string]bool)
	for _, e := range cp.parseErrs {
		if unparsed[e.Pos.Filename] {
			continue
		}
		unparsed[e.Pos.Filename] = true
		if d, ok := spanDiag(reader, e.Pos, e.Pos, e.Msg, SeverityError); ok {
			d.Source = SourceSyntax
			out = append(out, d)
		}
	}
	for _, n := range cp.notes {
		if d, ok := spanDiag(reader, cp.fset.Position(n.pos), cp.fset.Position(n.end), n.msg, SeverityError); ok && !unparsed[d.File] {
			d.Source, d.Rule = n.source, true
			out = append(out, d)
		}
	}
	for _, group := range groupTypeErrors(cp.typeErrs) {
		if typecheck.OfUntyped(group[0].Msg) {
			continue
		}
		for _, d := range typeDiags(reader, cp.fset, group) {
			if !unparsed[d.File] {
				out = append(out, d)
			}
		}
	}
	return out
}

// typeDiags converts one error of go/types, with the secondary errors that
// follow it, into diagnostics: the error itself, naming the other locations,
// and one at each of those pointing back.
func typeDiags(reader overlay.FileReader, fset *token.FileSet, group []types.Error) []Diag {
	d, ok := typeDiag(reader, fset, group[0])
	if !ok {
		return nil
	}
	for _, secondary := range group[1:] {
		if at, ok := typeDiag(reader, fset, secondary); ok {
			d.Related = append(d.Related, related(&at, strings.TrimPrefix(secondary.Msg, secondaryPrefix)))
		}
	}
	out := []Diag{d}
	for _, r := range d.Related {
		other := d
		other.File, other.StartLine, other.StartCol, other.EndLine, other.EndCol = r.File, r.StartLine, r.StartCol, r.EndLine, r.EndCol
		other.Message += " (see details)"
		other.Related = []Related{related(&d, "")}
		out = append(out, other)
	}
	return out
}

// related refers to d's location with msg.
func related(d *Diag, msg string) Related {
	return Related{File: d.File, StartLine: d.StartLine, StartCol: d.StartCol, EndLine: d.EndLine, EndCol: d.EndCol, Message: msg}
}

// typeDiag converts err alone into a Diag.
func typeDiag(reader overlay.FileReader, fset *token.FileSet, err types.Error) (Diag, bool) {
	start, end, ok := typeErrorRange(fset, err)
	if !ok {
		start = fset.Position(err.Pos)
		end = start
	}
	if end.Offset <= start.Offset {
		if text, readErr := reader.ReadFile(start.Filename); readErr == nil {
			end.Offset = delimiterEnd(text, start.Offset)
		}
		// diagAt extends what is still empty over the token there, which a
		// delimiter is not.
	}
	d, ok := diagAt(reader, start, end, importMessage(err.Msg), SeverityError)
	if !ok {
		return Diag{}, false
	}
	d.Source = SourceCompiler
	d.Rule = refusedByRule(err.Msg)
	d.Code = errorCode(err)
	d.Unnecessary = d.Code == "UnusedVar" || d.Code == "UnusedImport"
	return d, true
}

// checkedReader reads the content cp was checked against, falling back to
// another reader for a file a position names that cp did not check (a
// //line directive's target).
type checkedReader struct {
	cp       *CheckedPackage
	fallback overlay.FileReader
}

// ReadFile implements overlay.FileReader.
func (r checkedReader) ReadFile(path string) ([]byte, error) {
	if text, ok := r.cp.FileText(path); ok {
		return text, nil
	}
	return r.fallback.ReadFile(path)
}

// readOnce reads each path from reader once, for one caller.
type readOnce struct {
	reader overlay.FileReader
	files  map[string]readResult
}

type readResult struct {
	text []byte
	err  error
}

// ReadFile implements overlay.FileReader.
func (r *readOnce) ReadFile(path string) ([]byte, error) {
	res, ok := r.files[path]
	if !ok {
		res.text, res.err = r.reader.ReadFile(path)
		r.files[path] = res
	}
	return res.text, res.err
}

// diagAt is spanDiag for a span that should not be empty: when start and end
// are equal, end is extended to the end of the token starting at start, so
// the diagnostic is never zero-width when the underlying source has an
// identifier, keyword or literal there.
func diagAt(reader overlay.FileReader, start, end token.Position, msg string, sev Severity) (Diag, bool) {
	if end.Offset <= start.Offset {
		if text, err := reader.ReadFile(start.Filename); err == nil {
			end.Offset = identEnd(text, start.Offset)
		}
	}
	return spanDiag(reader, start, end, msg, sev)
}

// spanDiag builds a Diag spanning [start, end), which is empty if end is not
// after start.
func spanDiag(reader overlay.FileReader, start, end token.Position, msg string, sev Severity) (Diag, bool) {
	text, err := reader.ReadFile(start.Filename)
	if err != nil {
		return Diag{}, false
	}
	startPos, ok := overlay.UTF16PositionForByteOffset(text, start.Offset)
	if !ok {
		return Diag{}, false
	}
	endPos := startPos
	if end.Offset > start.Offset {
		if e, ok := overlay.UTF16PositionForByteOffset(text, end.Offset); ok {
			endPos = e
		}
	}
	return Diag{
		File:      start.Filename,
		StartLine: startPos.Line,
		StartCol:  startPos.Character,
		EndLine:   endPos.Line,
		EndCol:    endPos.Character,
		Message:   msg,
		Severity:  sev,
	}, true
}

// identEnd returns the byte offset one past the token starting at offset in
// text — an identifier, keyword, or literal (string, rune, number) — or
// offset itself if text[offset:] does not start with one of those.
func identEnd(text []byte, offset int) int {
	if offset < 0 || offset >= len(text) {
		return offset
	}
	fset := token.NewFileSet()
	f := fset.AddFile("", fset.Base(), len(text)-offset)
	var s scanner.Scanner
	s.Init(f, text[offset:], nil, 0)
	pos, tok, lit := s.Scan()
	if f.Offset(pos) != 0 {
		return offset
	}
	switch {
	case tok.IsLiteral(): // IDENT, INT, FLOAT, IMAG, CHAR, STRING
		return offset + len(lit)
	case tok.IsKeyword():
		return offset + len(tok.String())
	default:
		return offset
	}
}
