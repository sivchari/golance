package langfeat

import (
	"go/types"
	"slices"
)

// Fit weights: how directly a candidate yields the expected type.
const (
	fitDirect   = 1.0
	fitAddress  = 0.9
	fitDeref    = 0.8
	fitUntyped  = 0.75
	fitCompared = 0.9 // a local about to be compared in a condition
	fitNil      = 0.5
	fitConverts = 0.45
)

// fit describes how a candidate's value satisfies the expectation.
type fit struct {
	weight float64 // 0 if it does not
	prefix string  // operator the value needs, "&" or "*"
	call   bool    // the candidate must be called
	spread bool    // the value needs "..." after it
	conv   types.Type
}

// fitValue reports how the value of obj, of type t, satisfies the
// expectation. addressable says whether "&" may be applied to it.
func (c *completer) fitValue(obj types.Object, t types.Type, addressable bool) fit {
	switch o := obj.(type) {
	case *types.Builtin:
		return c.fitBuiltin(o.Name())
	case *types.Nil:
		if c.exp.typ != nil && len(c.exp.mods) == 0 && nillable(c.exp.typ) {
			return fit{weight: fitNil}
		}
		return fit{}
	}
	if t == nil || !validType(t) {
		return fit{}
	}
	if value := c.applyMods(t, addressable); value != nil {
		if f := c.fitDirectly(obj, value); f.weight > 0 {
			return f
		}
	}
	if f := c.fitCall(obj, t); f.weight > 0 {
		return f
	}
	if f := c.fitIndirectly(t, addressable); f.weight > 0 {
		return f
	}
	if v, ok := obj.(*types.Var); ok && c.exp.condition && c.isLocal(v) {
		return fit{weight: fitCompared}
	}
	return fit{}
}

// fitCall reports whether calling a value of type t yields what is expected.
func (c *completer) fitCall(obj types.Object, t types.Type) fit {
	sig, ok := t.Underlying().(*types.Signature)
	if !ok || !c.callable(obj, sig) {
		return fit{}
	}
	if len(c.exp.assignees) > 1 {
		if c.resultsFit(sig, c.exp.assignees) {
			return fit{weight: fitDirect, call: true}
		}
		return fit{}
	}
	if sig.Results().Len() != 1 {
		return fit{}
	}
	value := c.applyMods(sig.Results().At(0).Type(), false)
	if value == nil {
		return fit{}
	}
	f := c.fitDirectly(obj, value)
	f.call = f.weight > 0
	return f
}

// fitIndirectly reports whether a value of type t yields what is expected
// once addressed, dereferenced or converted.
func (c *completer) fitIndirectly(t types.Type, addressable bool) fit {
	want := c.exp.typ
	if len(c.exp.mods) > 0 || !c.exp.hasType() {
		return fit{}
	}
	if !types.IsInterface(want) {
		if addressable && c.assignable(types.NewPointer(t), want) {
			return fit{weight: fitAddress, prefix: "&"}
		}
		if ptr, ok := t.Underlying().(*types.Pointer); ok && c.assignable(ptr.Elem(), want) {
			return fit{weight: fitDeref, prefix: "*"}
		}
	}
	if convertibleBasics(t, want) {
		return fit{weight: fitConverts, conv: want}
	}
	return fit{}
}

// fitDirectly compares a value of type t with the expectation, without
// calling, addressing or converting it.
func (c *completer) fitDirectly(obj types.Object, t types.Type) fit {
	e := &c.exp
	switch {
	case e.kinds != 0 && kindsOf(t)&e.kinds != 0,
		e.convertTo != nil && types.ConvertibleTo(t, e.convertTo):
		return fit{weight: fitDirect}
	case !e.hasType():
		// A channel to receive from fits whatever it carries.
		if e.typ == nil && slices.Contains(e.mods, modReceive) {
			return fit{weight: fitDirect}
		}
	case c.assignable(t, e.typ):
		if isUntypedType(t) && !types.Identical(t, e.typ) && obj != nil && obj.Parent() != types.Universe {
			return fit{weight: fitUntyped}
		}
		return fit{weight: fitDirect}
	case e.spread && c.assignable(t, types.NewSlice(e.typ)):
		return fit{weight: fitDirect, spread: true}
	}
	return fit{}
}

// applyMods returns the type the expression has once the operators before
// the cursor are applied to a value of type t, or nil if they cannot be.
func (c *completer) applyMods(t types.Type, addressable bool) types.Type {
	for _, mod := range slices.Backward(c.exp.mods) {
		switch mod {
		case modReference:
			if !addressable {
				return nil
			}
			t = types.NewPointer(t)
		case modDeref:
			p, ok := t.Underlying().(*types.Pointer)
			if !ok {
				return nil
			}
			t = p.Elem()
		case modReceive:
			ch, ok := t.Underlying().(*types.Chan)
			if !ok || ch.Dir() == types.SendOnly {
				return nil
			}
			t = ch.Elem()
		}
	}
	return t
}

// callable reports whether a candidate of signature sig is worth calling:
// any function or method, or a function-typed value taking no arguments.
func (c *completer) callable(obj types.Object, sig *types.Signature) bool {
	if _, ok := obj.(*types.Func); ok {
		return true
	}
	return sig.Params().Len() == 0
}

// resultsFit reports whether sig's results can be assigned to assignees. A
// nil assignee takes any type: the number of results still has to match,
// which is all a ":=" of new names says.
func (c *completer) resultsFit(sig *types.Signature, assignees []types.Type) bool {
	if sig.Results().Len() != len(assignees) {
		return false
	}
	for i, want := range assignees {
		if want == nil || !validType(want) {
			continue
		}
		if !c.assignable(sig.Results().At(i).Type(), want) {
			return false
		}
	}
	return true
}

// assignable reports whether a value of type t can be used where want is
// expected, treating the expectation's free type parameters as open.
func (c *completer) assignable(t, want types.Type) bool {
	if len(c.exp.free) > 0 {
		u := newUnifier(c.exp.free)
		if tp, ok := types.Unalias(want).(*types.TypeParam); ok && u.params[tp] {
			iface, ok := tp.Underlying().(*types.Interface)
			return ok && !isUnconstrained(iface) && types.Satisfies(t, iface)
		}
		return u.unify(want, t) && u.satisfied()
	}
	if ok, decided := untypedAssignable(t, want); decided {
		return ok
	}
	return types.AssignableTo(t, want)
}

// untypedAssignable decides assignability of an untyped constant's type to a
// basic type, which types.AssignableTo gets wrong without the value
// (golang.org/issue/32146). decided is false for anything else.
func untypedAssignable(t, want types.Type) (ok, decided bool) {
	b, isBasic := t.(*types.Basic)
	if !isBasic || b.Info()&types.IsUntyped == 0 || b.Kind() == types.UntypedNil {
		return false, false
	}
	w, isBasic := want.Underlying().(*types.Basic)
	if !isBasic {
		return false, false
	}
	accepts := types.IsFloat | types.IsComplex
	switch {
	case b.Info()&types.IsBoolean != 0:
		accepts = types.IsBoolean
	case b.Info()&types.IsString != 0:
		accepts = types.IsString
	case b.Info()&types.IsInteger != 0:
		accepts = types.IsNumeric
	}
	return w.Info()&accepts != 0, true
}

// fitBuiltin reports how a call of the builtin name satisfies the
// expectation.
func (c *completer) fitBuiltin(name string) fit {
	e := &c.exp
	if !e.hasType() || len(e.mods) > 0 {
		return fit{}
	}
	ok := false
	switch under := e.typ.Underlying().(type) {
	case *types.Basic:
		ok = (name == builtinLen || name == builtinCap) && under.Info()&types.IsInteger != 0
	case *types.Slice:
		ok = name == builtinAppend || name == builtinMake
	case *types.Map, *types.Chan:
		ok = name == builtinMake
	case *types.Pointer:
		ok = name == builtinNew
	}
	if !ok {
		return fit{}
	}
	return fit{weight: fitConverts, call: true}
}

// fitType reports whether naming the type t satisfies a type position, and
// with which operator: "*" if only a pointer to t does.
func (c *completer) fitType(t types.Type) (prefix string, ok bool) {
	for range c.exp.stars {
		t = types.NewPointer(t)
	}
	if c.typeMatches(t) {
		return "", true
	}
	e := &c.exp
	if e.stars == 0 && !types.IsInterface(t) && (e.assertableFrom != nil || e.typ != nil) && c.typeMatches(types.NewPointer(t)) {
		return "*", true
	}
	return "", false
}

// typeMatches reports whether the type t may be written in the type
// position.
func (c *completer) typeMatches(t types.Type) bool {
	e := &c.exp
	switch {
	case !c.assertable(t),
		e.comparable && !types.Comparable(t),
		e.kinds != 0 && kindsOf(t)&e.kinds == 0,
		slices.ContainsFunc(e.seenTypes, func(seen types.Type) bool { return types.Identical(seen, t) }):
		return false
	}
	return e.typ == nil || c.assignable(t, e.typ)
}

// assertable reports whether a type assertion to t is possible and useful.
func (c *completer) assertable(t types.Type) bool {
	from := c.exp.assertableFrom
	if from == nil {
		return true
	}
	if types.Identical(from, t) {
		return false
	}
	iface, ok := from.Underlying().(*types.Interface)
	return !ok || types.AssertableTo(iface, t)
}

// constrainsTypes reports whether a type position rules any type out.
func (e *expectation) constrainsTypes() bool {
	return e.assertableFrom != nil || e.comparable || len(e.seenTypes) > 0 || e.kinds != 0 || e.typ != nil
}

func nillable(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Interface, *types.Slice, *types.Map, *types.Chan, *types.Signature:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	}
	return false
}

// kindsOf returns the shapes of t's underlying type.
func kindsOf(t types.Type) typeKind {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return kindSlice
	case *types.Array:
		return kindArray
	case *types.Pointer:
		if _, ok := u.Elem().Underlying().(*types.Array); ok {
			return kindArray
		}
	case *types.Map:
		return kindMap
	case *types.Chan:
		return kindChan
	case *types.Signature:
		if isRangeFunc(u) {
			return kindFunc | kindRangeFunc
		}
		return kindFunc
	case *types.Basic:
		return basicKinds(u.Info())
	}
	return 0
}

// isRangeFunc reports whether sig has the shape of an iterator.
func isRangeFunc(sig *types.Signature) bool {
	if sig.Params().Len() != 1 || sig.Results().Len() != 0 {
		return false
	}
	_, ok := sig.Params().At(0).Type().Underlying().(*types.Signature)
	return ok
}

func basicKinds(info types.BasicInfo) typeKind {
	var k typeKind
	if info&types.IsString != 0 {
		k |= kindString
	}
	if info&types.IsInteger != 0 {
		k |= kindInteger
	}
	if info&types.IsNumeric != 0 {
		k |= kindNumeric
	}
	if info&types.IsComplex != 0 {
		k |= kindComplex
	}
	return k
}

// convertibleBasics reports whether a conversion from t to want is one worth
// offering: between numeric types, or between string types.
func convertibleBasics(t, want types.Type) bool {
	from, ok := t.Underlying().(*types.Basic)
	if !ok || from.Info()&types.IsUntyped != 0 {
		return false
	}
	to, ok := want.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	numeric := from.Info()&types.IsNumeric != 0 && to.Info()&types.IsNumeric != 0
	str := from.Info()&types.IsString != 0 && to.Info()&types.IsString != 0
	return (numeric || str) && types.ConvertibleTo(t, want)
}
