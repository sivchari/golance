package langfeat

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/check"
)

// unknownType is what go/types writes for a type it could not determine.
var unknownType = types.Typ[types.Invalid].String()

// MentionsUnknownType reports whether text, written from the types of a
// check, says of one that it is not known.
func MentionsUnknownType(text ...string) bool {
	for _, t := range text {
		if strings.Contains(t, unknownType) {
			return true
		}
	}
	return false
}

// Unknown reports whether the hover rests on a type the check does not know.
func (i *HoverInfo) Unknown() bool {
	return MentionsUnknownType(i.Signature, i.Brief, i.Note, i.Embedded, i.Methods)
}

// OnIdentifier reports whether offset (a byte offset from the start of file)
// is on an identifier, something a query can be about.
func OnIdentifier(cp *check.CheckedPackage, file string, offset int) bool {
	path := enclosingNodes(cp, file, offset)
	return identAt(path) != nil
}

// CompletesMembers reports whether Completion at offset in text, the content
// of file, offers the members of what a selector selects from.
func CompletesMembers(cp *check.CheckedPackage, text []byte, file string, offset int) bool {
	start := scanIdentBack(text, min(max(offset, 0), len(text)))
	_, pos, _, err := locate(cp, file, start)
	return err == nil && enclosingSelector(enclosingNodes(cp, file, start), pos) != nil
}

// CalleeUnknown reports whether the function SignatureHelp would describe at
// offset has no type the check knows, leaving no signature to help with.
func CalleeUnknown(cp *check.CheckedPackage, file string, offset int) bool {
	astFile, pos, _, err := locate(cp, file, offset)
	if err != nil {
		return false
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	fun, call := signatureTarget(cp.Info(), path, pos, false)
	if call == nil {
		return false
	}
	if id := calleeIdent(fun); id != nil {
		if _, builtin := cp.Info().Uses[id].(*types.Builtin); builtin {
			return false
		}
	}
	t := cp.Info().TypeOf(fun)
	return t == nil || MentionsUnknownType(t.String())
}

// enclosingNodes returns the nodes around offset in file, innermost first.
func enclosingNodes(cp *check.CheckedPackage, file string, offset int) []ast.Node {
	astFile, pos, _, err := locate(cp, file, offset)
	if err != nil {
		return nil
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	return path
}
