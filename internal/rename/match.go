package rename

import (
	"go/types"
	"strconv"
)

// implements reports whether named's method set, or its pointer's, has every
// method of iface with a matching signature. It compares types by name rather
// than identity, so that the two may come from different checks, and lets a
// type parameter stand for any one type.
func implements(iface *types.Interface, named *types.Named) bool {
	if iface.NumMethods() == 0 {
		return false
	}
	set := types.NewMethodSet(types.NewPointer(named))
	bound := make(map[*types.TypeParam]types.Type)
	for i := range iface.NumMethods() {
		want := iface.Method(i)
		var have *types.Func
		for j := range set.Len() {
			if fn, ok := set.At(j).Obj().(*types.Func); ok && sameID(fn, want) {
				have = fn
				break
			}
		}
		if have == nil || !matchType(want.Signature(), have.Signature(), bound) {
			return false
		}
	}
	return true
}

// sameID reports whether a and b are the same method name to the language.
func sameID(a, b *types.Func) bool {
	return a.Name() == b.Name() && (a.Exported() || a.Pkg() != nil && b.Pkg() != nil && a.Pkg().Path() == b.Pkg().Path())
}

func matchType(a, b types.Type, bound map[*types.TypeParam]types.Type) bool {
	a, b = types.Unalias(a), types.Unalias(b)
	if p, ok := a.(*types.TypeParam); ok {
		return bind(p, b, bound)
	}
	if p, ok := b.(*types.TypeParam); ok {
		return bind(p, a, bound)
	}
	switch a := a.(type) {
	case *types.Basic:
		b, ok := b.(*types.Basic)
		return ok && a.Kind() == b.Kind()
	case *types.Signature:
		b, ok := b.(*types.Signature)
		return ok && a.Variadic() == b.Variadic() && matchTuple(a.Params(), b.Params(), bound) && matchTuple(a.Results(), b.Results(), bound)
	case *types.Named:
		b, ok := b.(*types.Named)
		return ok && matchNamed(a, b, bound)
	}
	if elem, ok := elemType(a); ok {
		other, ok := elemType(b)
		return ok && shape(a) == shape(b) && matchType(elem, other, bound)
	}
	// Unnamed structs and interfaces: their printed form names every type by
	// package path.
	return types.TypeString(a, nil) == types.TypeString(b, nil)
}

// elemType returns the element of a type built from one other, or from a
// key: the key is part of its shape, compared by name.
func elemType(t types.Type) (types.Type, bool) {
	switch t := t.(type) {
	case *types.Map:
		return t.Elem(), true
	case *types.Pointer:
		return t.Elem(), true
	case *types.Slice:
		return t.Elem(), true
	case *types.Array:
		return t.Elem(), true
	case *types.Chan:
		return t.Elem(), true
	}
	return nil, false
}

// shape tells the types elemType accepts apart.
func shape(t types.Type) string {
	switch t := t.(type) {
	case *types.Pointer:
		return "*"
	case *types.Slice:
		return "[]"
	case *types.Array:
		return "[" + strconv.FormatInt(t.Len(), 10) + "]"
	case *types.Chan:
		return "chan" + strconv.Itoa(int(t.Dir()))
	case *types.Map:
		return "map[" + types.TypeString(t.Key(), nil) + "]"
	}
	return ""
}

func bind(p *types.TypeParam, t types.Type, bound map[*types.TypeParam]types.Type) bool {
	if have, ok := bound[p]; ok {
		return types.TypeString(have, nil) == types.TypeString(t, nil)
	}
	bound[p] = t
	return true
}

func matchTuple(a, b *types.Tuple, bound map[*types.TypeParam]types.Type) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := range a.Len() {
		if !matchType(a.At(i).Type(), b.At(i).Type(), bound) {
			return false
		}
	}
	return true
}

func matchNamed(a, b *types.Named, bound map[*types.TypeParam]types.Type) bool {
	ap, bp := a.Obj().Pkg(), b.Obj().Pkg()
	if a.Obj().Name() != b.Obj().Name() || (ap == nil) != (bp == nil) || ap != nil && ap.Path() != bp.Path() {
		return false
	}
	aa, ba := a.TypeArgs(), b.TypeArgs()
	if aa.Len() != ba.Len() {
		return false
	}
	for i := range aa.Len() {
		if !matchType(aa.At(i), ba.At(i), bound) {
			return false
		}
	}
	return true
}
