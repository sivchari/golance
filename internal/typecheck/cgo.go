package typecheck

import (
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
	if !slices.ContainsFunc(errs, isCgoFollowUpShape) {
		return errs
	}
	opaque := opaqueTypeNames(pkg)
	if len(opaque) == 0 {
		return errs
	}
	return slices.DeleteFunc(errs, func(e types.Error) bool {
		return isCgoFollowUpShape(e) && namesAny(e.Msg, opaque)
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

// namesAny reports whether msg names one of types in type position.
func namesAny(msg string, names map[string]bool) bool {
	for _, m := range typeInMessage.FindAllStringSubmatch(msg, -1) {
		// The printed type may be composite (*T, []T, map[T]U, func(T)).
		parts := strings.FieldsFunc(m[1], func(r rune) bool { return strings.ContainsRune("*[](){},;:", r) })
		if slices.ContainsFunc(parts, func(part string) bool { return names[part] }) {
			return true
		}
	}
	return false
}

// opaqueTypeNames returns the names, as go/types prints them in an error
// about pkg, of the types whose underlying type, or an embedded field of it,
// is invalid.
func opaqueTypeNames(pkg *types.Package) map[string]bool {
	names := make(map[string]bool)
	seen := map[*types.Package]bool{pkg: true}

	var walk func(scope *types.Scope, qualifiers []string)
	walk = func(scope *types.Scope, qualifiers []string) {
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok || !isOpaque(tn.Type()) {
				continue
			}
			for _, q := range qualifiers {
				names[q+name] = true
			}
		}
		for child := range scope.Children() {
			walk(child, qualifiers)
		}
	}
	walk(pkg.Scope(), []string{""})

	queue := slices.Clone(pkg.Imports())
	for len(queue) > 0 {
		imp := queue[0]
		queue = queue[1:]
		if seen[imp] {
			continue
		}
		seen[imp] = true
		queue = append(queue, imp.Imports()...)
		walk(imp.Scope(), []string{imp.Name() + ".", strconv.Quote(imp.Path()) + "."})
	}
	return names
}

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
