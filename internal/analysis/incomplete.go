package analysis

import (
	"go/ast"
	"go/types"
	"slices"
)

// illTyped reports whether pkg is unfit for the analyzers that need correct
// types: it has errors, or go/types left a value or type of it invalid.
//
// go/types reports no error for a use of what a dependency that does not
// type-check failed to declare, and those analyzers panic on it. A package
// using cgo is full of such uses, as cgo is not run, and is left to the
// recovery from those panics: most analyzers still work on it.
func illTyped(pkg *Package) bool {
	if pkg.Broken {
		return true
	}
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
	for _, objects := range []map[*ast.Ident]types.Object{pkg.Info.Defs, pkg.Info.Uses} {
		for _, obj := range objects {
			// Other objects, such as package names and labels, have no type.
			switch obj.(type) {
			case *types.Var, *types.Const, *types.Func, *types.TypeName:
				if invalidType(obj.Type()) {
					return true
				}
			}
		}
	}
	return false
}

// invalidType reports whether t is, or is made of, the invalid type. Of a
// named type only the underlying type itself and the type arguments are looked
// at, which also keeps a recursive type from looping.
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
		for v := range t.Variables() {
			if invalidType(v.Type()) {
				return true
			}
		}
	case *types.Struct:
		for v := range t.Fields() {
			if invalidType(v.Type()) {
				return true
			}
		}
	case *types.Named:
		return t.Underlying() == types.Typ[types.Invalid] ||
			slices.ContainsFunc(slices.Collect(t.TypeArgs().Types()), invalidType)
	}
	return false
}
