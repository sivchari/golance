package analysis

import (
	"go/ast"
	"go/types"
	"iter"
	"slices"
)

// lacksTypes reports whether go/types left a value or type of pkg invalid.
//
// It reports no error for a use of what a dependency that does not type-check
// failed to declare, and analyzers needing correct types panic on it. A
// package using cgo is full of such uses, as cgo is not run, and is left to
// the recovery from those panics: most analyzers still work on it.
func lacksTypes(pkg *Package) bool {
	if slices.ContainsFunc(pkg.Files, importsC) {
		return false
	}
	for _, tv := range pkg.Info.Types {
		// A builtin has no type of its own.
		if !tv.IsBuiltin() && invalidType(tv.Type) {
			return true
		}
	}
	// A value of an invalid type has no entry of its own in Types.
	return declaresInvalid(pkg.Info.Defs) || declaresInvalid(pkg.Info.Uses)
}

func declaresInvalid(objects map[*ast.Ident]types.Object) bool {
	for _, obj := range objects {
		if invalidObject(obj) {
			return true
		}
	}
	return false
}

// invalidObject reports whether obj, which may be nil, is declared with an
// invalid type.
func invalidObject(obj types.Object) bool {
	switch obj.(type) {
	case *types.Var, *types.Const, *types.Func, *types.TypeName:
		return invalidType(obj.Type())
	default:
		// Other objects, such as package names and labels, have no type.
		return false
	}
}

// invalidType reports whether t is, or is made of, the invalid type.
func invalidType(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
		return t.Kind() == types.Invalid
	case *types.Map:
		return invalidType(t.Key()) || invalidType(t.Elem())
	case interface{ Elem() types.Type }: // pointer, slice, array, channel
		return invalidType(t.Elem())
	case *types.Signature:
		return invalidType(t.Params()) || invalidType(t.Results())
	case *types.Tuple:
		return invalidVars(t.Variables())
	case *types.Struct:
		return invalidVars(t.Fields())
	case *types.Named:
		return invalidNamed(t)
	default:
		return false
	}
}

func invalidVars(vars iter.Seq[*types.Var]) bool {
	for v := range vars {
		if invalidType(v.Type()) {
			return true
		}
	}
	return false
}

// invalidNamed looks no further into t than its type arguments and whether it
// has an underlying type, which also keeps a recursive type from looping.
func invalidNamed(t *types.Named) bool {
	if u, ok := t.Underlying().(*types.Basic); ok && u.Kind() == types.Invalid {
		return true
	}
	for arg := range t.TypeArgs().Types() {
		if invalidType(arg) {
			return true
		}
	}
	return false
}
