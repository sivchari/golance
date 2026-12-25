package typecheck

import (
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// cgoFollowUps are the messages go/types reports about the use of a type it
// does not know the underlying type of. A message outside this list, such as
// an undefined name, a wrong argument count or a failed import, is never
// attributed to C.
var cgoFollowUps = []string{
	"cannot convert ",
	"cannot use ",
	"mismatched types ",
	"non-numeric type ",
	"not defined on ",
	"must be integer",
	"cannot compare",
	"cannot range over ",
	"cannot index ",
	"cannot slice ",
	"cannot indirect ",
	"cannot call non-function ",
	"invalid constant type ",
	"invalid map key type ",
	"invalid composite literal type ",
	"invalid argument: ",
	"has no field or method ",
}

// quotedText matches a quoted string in a message: a constant's value or an
// import path.
var quotedText = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// OfUntyped reports whether message, of a type error, is about an operand
// without a type, or with a type made of one, which go/types holds to follow
// from another error and reports only as the first of a package. C is such a
// cause with no error of its own, as cgo is not run, so the code may well
// compile. Every other cause has its own error.
func OfUntyped(message string) bool {
	msg := quotedText.ReplaceAllString(message, `""`)
	// The words go/types itself looks for, past the start of the message.
	return strings.Index(msg, "invalid type") > 0 || strings.Index(msg, "invalid operand") > 0
}

// typeInMessage matches the text go/types prints where it names a type. For
// an operand of a type with no underlying type it prints "of invalid type
// type T", hence the optional second word.
var typeInMessage = regexp.MustCompile(`\b(?:type|types|and|as) (?:type )?(\S+)`)

// dropCgoFollowUps removes from errs, the errors of checking pkg, those that
// can follow from C's types being invalid without cgo preprocessing: a
// message of a cgoFollowUps shape naming a type defined from a C type,
// declared in pkg or in anything it imports. Such a use cannot be verified
// here, so a mistake involving one is left to the compiler.
//
// A type can also end up without an underlying type because its declaration
// is wrong; that declaration's own error is kept, so dropping the errors at
// its uses hides nothing.
func dropCgoFollowUps(pkg *types.Package, errs []types.Error) []types.Error {
	return slices.DeleteFunc(errs, func(e types.Error) bool {
		return isCgoFollowUpShape(e) && namesOpaqueType(pkg, e)
	})
}

func isCgoFollowUpShape(e types.Error) bool {
	// go/types suggests a near miss only for a name it can see is wrong, and
	// a missing method is not C's doing.
	if strings.Contains(e.Msg, "but does have ") || strings.Contains(e.Msg, "does not implement ") {
		return false
	}
	return slices.ContainsFunc(cgoFollowUps, func(shape string) bool { return strings.Contains(e.Msg, shape) })
}

// namesOpaqueType reports whether e, an error of checking pkg, names an
// opaque type in type position. It looks up only the types e names, so its
// cost does not grow with the declarations of pkg's dependencies.
func namesOpaqueType(pkg *types.Package, e types.Error) bool {
	var found bool
	// The packages looked into include ones only referred to so far.
	ReadScopes(func() {
		for _, m := range typeInMessage.FindAllStringSubmatch(e.Msg, -1) {
			// The printed type may be composite (*T, []T, map[T]U, func(T)).
			parts := strings.FieldsFunc(m[1], func(r rune) bool { return strings.ContainsRune("*[](){},;:", r) })
			if slices.ContainsFunc(parts, func(name string) bool { return isOpaque(lookupType(pkg, e.Pos, name)) }) {
				found = true
				return
			}
		}
	})
	return found
}

// lookupType returns the type that go/types prints as name in an error about
// pkg at pos, or nil if there is none.
func lookupType(pkg *types.Package, pos token.Pos, name string) types.Type {
	var obj types.Object
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		if imp := findImport(pkg, name[:dot]); imp != nil {
			obj = imp.Scope().Lookup(name[dot+1:])
		}
	} else {
		scope := pkg.Scope().Innermost(pos)
		if scope == nil {
			scope = pkg.Scope()
		}
		// Pass over a variable that shadows the type it is named after.
		for ; scope != nil; scope = scope.Parent() {
			if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
				obj = tn
				break
			}
		}
	}
	if tn, ok := obj.(*types.TypeName); ok {
		return tn.Type()
	}
	return nil
}

// findImport returns the package that go/types refers to as qualifier in an
// error about pkg: by name, or by quoted path where the name is ambiguous. It
// is imported by pkg directly or indirectly, and nil if there is none.
func findImport(pkg *types.Package, qualifier string) *types.Package {
	path, err := strconv.Unquote(qualifier)
	quoted := err == nil
	matches := func(p *types.Package) bool {
		if quoted {
			return p.Path() == path
		}
		return p.Name() == qualifier
	}
	// Direct imports first: they are nearly always the answer.
	if i := slices.IndexFunc(pkg.Imports(), matches); i >= 0 {
		return pkg.Imports()[i]
	}
	seen := map[*types.Package]bool{pkg: true}
	queue := slices.Clone(pkg.Imports())
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		if matches(p) {
			return p
		}
		queue = append(queue, p.Imports()...)
	}
	return nil
}

// isOpaque reports whether t is a named type whose underlying type, or an
// embedded field of it, is invalid.
func isOpaque(t types.Type) bool {
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	switch u := named.Underlying().(type) {
	case *types.Basic:
		return u.Kind() == types.Invalid
	case *types.Struct:
		for f := range u.Fields() {
			if f.Embedded() && f.Type() == types.Typ[types.Invalid] {
				return true
			}
		}
	}
	return false
}
