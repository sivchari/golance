package langfeat

import "go/types"

// unifier binds type parameters by matching a generic type against a
// concrete one, as far as completion needs: it covers the type constructors
// found in parameter lists and leaves the rest unbound.
type unifier struct {
	bound  map[*types.TypeParam]types.Type
	params map[*types.TypeParam]bool
}

func newUnifier(params []*types.TypeParam) *unifier {
	u := &unifier{bound: map[*types.TypeParam]types.Type{}, params: map[*types.TypeParam]bool{}}
	for _, p := range params {
		u.params[p] = true
	}
	return u
}

// unify reports whether t can have the shape of generic, binding parameters
// as it goes.
func (u *unifier) unify(generic, t types.Type) bool {
	switch g := types.Unalias(generic).(type) {
	case *types.TypeParam:
		return u.bind(g, t)
	case *types.Named:
		return u.unifyNamed(g, t)
	case *types.Pointer, *types.Slice, *types.Array, *types.Map, *types.Chan, *types.Signature:
		return u.unifyConstructed(g, t.Underlying())
	default:
		return types.AssignableTo(t, g)
	}
}

// unifyConstructed matches the unnamed composite type generic against t.
func (u *unifier) unifyConstructed(generic, t types.Type) bool {
	if g, ok := generic.(*types.Signature); ok {
		s, ok := t.(*types.Signature)
		return ok && u.unifyTuple(g.Params(), s.Params()) && u.unifyTuple(g.Results(), s.Results())
	}
	if m, ok := generic.(*types.Map); ok {
		other, ok := t.(*types.Map)
		return ok && u.unify(m.Key(), other.Key()) && u.unify(m.Elem(), other.Elem())
	}
	single, isSingle := generic.(interface{ Elem() types.Type })
	elem, ok := elemOf(generic, t)
	return isSingle && ok && u.unify(single.Elem(), elem)
}

// elemOf returns t's element type if t has the same single-element shape as
// generic.
func elemOf(generic, t types.Type) (types.Type, bool) {
	switch g := generic.(type) {
	case *types.Pointer:
		if p, ok := t.(*types.Pointer); ok {
			return p.Elem(), true
		}
	case *types.Slice:
		if s, ok := t.(*types.Slice); ok {
			return s.Elem(), true
		}
	case *types.Array:
		if a, ok := t.(*types.Array); ok && a.Len() == g.Len() {
			return a.Elem(), true
		}
	case *types.Chan:
		if ch, ok := t.(*types.Chan); ok {
			return ch.Elem(), true
		}
	}
	return nil, false
}

func (u *unifier) bind(p *types.TypeParam, t types.Type) bool {
	if !u.params[p] {
		return types.Identical(p, t)
	}
	if prev := u.bound[p]; prev != nil {
		return types.Identical(prev, t) || types.AssignableTo(t, prev)
	}
	u.bound[p] = t
	return true
}

func (u *unifier) unifyNamed(g *types.Named, t types.Type) bool {
	if g.TypeArgs().Len() == 0 {
		return types.AssignableTo(t, g)
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Origin() != g.Origin() || n.TypeArgs().Len() != g.TypeArgs().Len() {
		return false
	}
	for i := range g.TypeArgs().Len() {
		if !u.unify(g.TypeArgs().At(i), n.TypeArgs().At(i)) {
			return false
		}
	}
	return true
}

func (u *unifier) unifyTuple(generic, t *types.Tuple) bool {
	if generic.Len() != t.Len() {
		return false
	}
	for i := range generic.Len() {
		if !u.unify(generic.At(i).Type(), t.At(i).Type()) {
			return false
		}
	}
	return true
}

// satisfied reports whether every bound type argument satisfies its
// parameter's constraint.
func (u *unifier) satisfied() bool {
	for p, t := range u.bound {
		iface, ok := p.Constraint().Underlying().(*types.Interface)
		if ok && !types.Satisfies(t, iface) {
			return false
		}
	}
	return true
}

// substitute replaces bound parameters in t.
func (u *unifier) substitute(t types.Type) types.Type {
	switch g := t.(type) {
	case *types.TypeParam:
		if b := u.bound[g]; b != nil {
			return b
		}
	case *types.Pointer:
		if e := u.substitute(g.Elem()); e != g.Elem() {
			return types.NewPointer(e)
		}
	case *types.Slice:
		if e := u.substitute(g.Elem()); e != g.Elem() {
			return types.NewSlice(e)
		}
	case *types.Array:
		if e := u.substitute(g.Elem()); e != g.Elem() {
			return types.NewArray(e, g.Len())
		}
	case *types.Map:
		return u.substituteMap(g)
	case *types.Chan:
		if e := u.substitute(g.Elem()); e != g.Elem() {
			return types.NewChan(g.Dir(), e)
		}
	case *types.Signature:
		return u.substituteSignature(g)
	case *types.Named:
		return u.substituteNamed(g)
	}
	return t
}

func (u *unifier) substituteMap(m *types.Map) types.Type {
	k, v := u.substitute(m.Key()), u.substitute(m.Elem())
	if k == m.Key() && v == m.Elem() {
		return m
	}
	return types.NewMap(k, v)
}

func (u *unifier) substituteSignature(sig *types.Signature) types.Type {
	params, pc := u.substituteTuple(sig.Params())
	results, rc := u.substituteTuple(sig.Results())
	if !pc && !rc {
		return sig
	}
	return types.NewSignatureType(nil, nil, nil, params, results, sig.Variadic())
}

func (u *unifier) substituteNamed(n *types.Named) types.Type {
	args := make([]types.Type, n.TypeArgs().Len())
	changed := false
	for i := range args {
		args[i] = u.substitute(n.TypeArgs().At(i))
		changed = changed || args[i] != n.TypeArgs().At(i)
	}
	if !changed {
		return n
	}
	inst, err := types.Instantiate(nil, n.Origin(), args, false)
	if err != nil {
		return n
	}
	return inst
}

func (u *unifier) substituteTuple(t *types.Tuple) (*types.Tuple, bool) {
	vars := make([]*types.Var, t.Len())
	changed := false
	for i := range vars {
		v := t.At(i)
		vars[i] = v
		if s := u.substitute(v.Type()); s != v.Type() {
			vars[i] = types.NewParam(v.Pos(), v.Pkg(), v.Name(), s)
			changed = true
		}
	}
	return types.NewTuple(vars...), changed
}
