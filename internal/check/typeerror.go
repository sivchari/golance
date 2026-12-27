package check

// What go/types knows about an error beyond the exported fields of
// types.Error. golang.org/x/tools reads the same unexported fields by
// reflection (internal/typesinternal), pending https://go.dev/issue/71803; a
// Go that drops them costs the code and the precise range, and fails
// TestErrorCode_ReadsGoTypesFields.

import (
	"bytes"
	"fmt"
	"go/scanner"
	"go/token"
	"go/types"
	"reflect"
	"strings"
)

// secondaryPrefix starts the message of an error that only adds a location to
// the error before it, as go/types reports "other declaration of x".
const secondaryPrefix = "\t"

// groupTypeErrors groups each error with the secondary errors following it.
func groupTypeErrors(errs []types.Error) [][]types.Error {
	var groups [][]types.Error
	for i, e := range errs {
		if len(groups) > 0 && strings.HasPrefix(e.Msg, secondaryPrefix) {
			groups[len(groups)-1] = append(groups[len(groups)-1], e)
			continue
		}
		groups = append(groups, errs[i:i+1:i+1])
	}
	return groups
}

// errorCode returns the name of err's error code, such as "UndeclaredName",
// or "" if it has none this binary knows.
func errorCode(err types.Error) string {
	f := reflect.ValueOf(err).FieldByName("go116code")
	if !f.IsValid() || !f.CanInt() {
		return ""
	}
	if i := f.Int(); i > 0 && i < int64(len(errorCodeNames)) {
		return errorCodeNames[i]
	}
	return ""
}

// typeErrorRange returns the span go/types computed for err, e.g. a whole
// call expression rather than its start. ok is false if it cannot be read or
// is empty.
func typeErrorRange(fset *token.FileSet, err types.Error) (start, end token.Position, ok bool) {
	v := reflect.ValueOf(err)
	startField := v.FieldByName("go116start")
	endField := v.FieldByName("go116end")
	if !startField.IsValid() || !endField.IsValid() || !startField.CanInt() || !endField.CanInt() {
		return token.Position{}, token.Position{}, false
	}
	startPos, endPos := token.Pos(startField.Int()), token.Pos(endField.Int())
	if !startPos.IsValid() || !endPos.IsValid() || startPos == endPos {
		return token.Position{}, token.Position{}, false
	}
	return fset.Position(startPos), fset.Position(endPos), true
}

// delimiterEnd returns where gopls ends an error that go/types reports at a
// position only: past the token starting at offset, so that a quoted import
// path is spanned whole, and on to the next byte that ends an operand. It
// returns offset if neither extends it. The rule is that of gopls'
// typeErrorEndPos (BSD license, see errorcodenames.go).
func delimiterEnd(text []byte, offset int) int {
	if offset < 0 || offset >= len(text) {
		return offset
	}
	end := offset
	fset := token.NewFileSet()
	f := fset.AddFile("", fset.Base(), len(text)-offset)
	var s scanner.Scanner
	s.Init(f, text[offset:], nil, scanner.ScanComments)
	if pos, tok, lit := s.Scan(); tok != token.SEMICOLON {
		end += f.Offset(pos) + len(lit)
	}
	if n := bytes.IndexAny(text[end:], " \n,():;[]+-*/"); n > 0 {
		end += n
	}
	return end
}

const (
	couldNotImport = "could not import "
	// unnamed is what go/types says of a package none of whose files has a
	// package clause.
	unnamed = ` (invalid package name: "")`
)

// NoProviderError is what an importer answers for a package no file of which
// has a package clause. It is shown as the reason the import failed, which it
// words as gopls does.
type NoProviderError struct{ Path string }

func (e NoProviderError) Error() string { return noProviderReason(e.Path) }

func noProviderReason(path string) string {
	return fmt.Sprintf("no required module provides package %q", path)
}

// NoProviderImport returns the path message, a type error's, says cannot be
// imported for the reason a [NoProviderError] gives.
func NoProviderImport(message string) (path string, ok bool) {
	rest, ok := strings.CutPrefix(message, couldNotImport)
	if !ok {
		return "", false
	}
	path, _, ok = strings.Cut(rest, " (")
	return path, ok && message == couldNotImport+path+" ("+noProviderReason(path)+")"
}

// importMessage returns msg, a go/types message, as gopls words it where the
// two differ.
func importMessage(msg string) string {
	rest, ok := strings.CutPrefix(msg, couldNotImport)
	if !ok {
		return msg
	}
	path, ok := strings.CutSuffix(rest, unnamed)
	if !ok {
		return msg
	}
	return couldNotImport + path + " (" + noProviderReason(path) + ")"
}
