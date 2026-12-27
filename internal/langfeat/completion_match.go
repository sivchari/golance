package langfeat

import (
	"go/token"
	"go/types"
	"slices"
)

// Fit weights: gopls lowers the score of a candidate that has to be
// converted, or that only fits because its constant has no type yet.
const (
	fitDirect   = 1.0
	fitUntyped  = 0.75
	fitFarConst = 0.5 // an untyped constant reached through a package
	fitConverts = 0.5
)

// maxDerivations bounds how many operators, calls and indexes in a row may
// turn a candidate into the expected type.
const maxDerivations = 3

// fit describes how a candidate's value satisfies the expectation.
type fit struct {
	weight float64 // 0 if it does not
	// prefix holds the operators the value needs before it, and suffix what
	// follows its name, or the call of it.
	prefix string
	suffix []suffixOp
	call   bool // the candidate must be called
	spread bool // the value needs "..." after it
	conv   types.Type
	// short marks a call returning another number of values than are
	// assigned.
	short bool
}

// suffixOp takes an element or a slice of a candidate's value.
type suffixOp uint8

const (
	opIndex suffixOp = iota // "[i]"
	opSlice                 // "[:]"
)

// fitKey is all that fitValue's answer depends on once the expectation is
// set.
type fitKey struct {
	t           types.Type
	isFunc      bool // the value is a function or method, not what holds one
	universe    bool // an untyped constant declared by the language
	addressable bool
	far         bool
}

// fitValue reports how the value of obj, of type t, satisfies the
// expectation, as it is or once an operator, a call or an index is applied.
// addressable says whether "&" may be applied to it, and far that it is
// reached through a package.
func (c *completer) fitValue(obj types.Object, t types.Type, addressable, far bool) fit {
	switch obj.(type) {
	case *types.Builtin:
		return fit{}
	case *types.Nil:
		if c.exp.typ != nil && len(c.exp.mods) == 0 && nillable(c.exp.typ) {
			return fit{weight: fitDirect}
		}
		return fit{}
	}
	if t == nil || !validType(t) {
		return fit{}
	}
	// With nothing to compare a type with, nothing made of the value fits
	// either.
	if e := &c.exp; !e.hasType() && e.kinds == 0 && len(e.mods) == 0 && e.convertTo == nil {
		return c.fitResults(obj, t)
	}
	// The deep search asks about the same few types thousands of times, and
	// telling assignability and convertibility apart is most of its work.
	_, isFunc := obj.(*types.Func)
	key := fitKey{t: t, isFunc: isFunc, universe: obj.Parent() == types.Universe, addressable: addressable, far: far}
	f, ok := c.fits[key]
	if !ok {
		if f = c.derive(obj, t, addressable, far, maxDerivations); f.weight == 0 {
			f = c.fitResults(obj, t)
		}
		if c.fits == nil {
			c.fits = map[fitKey]fit{}
		}
		c.fits[key] = f
	}
	return f
}

// fitResults rates a call returning other than one result against the values
// wanted of it.
func (c *completer) fitResults(obj types.Object, t types.Type) fit {
	sig, ok := t.Underlying().(*types.Signature)
	want := len(c.exp.assignees)
	if !ok || want == 0 || sig.Results().Len() == 1 || !c.callable(obj, sig) {
		return fit{}
	}
	if n := sig.Results().Len(); n != want && (!c.exp.variadicAssignees || n < want-1) {
		return fit{short: true}
	}
	if c.resultsFit(sig) {
		return fit{weight: fitDirect, call: true}
	}
	return fit{}
}

// derive compares a value of type t with the expectation, and then what can
// be made of it in at most left steps. The first that fits wins.
func (c *completer) derive(obj types.Object, t types.Type, addressable, far bool, left int) fit {
	if value := c.applyMods(t, addressable); value != nil {
		if f := c.fitDirectly(obj, value, far); f.weight > 0 {
			// "go" and "defer" take a call of what is a function.
			f.call = f.call || c.exp.call && isFuncType(value)
			return f
		}
	}
	if left == 0 {
		return fit{}
	}
	next := deriver(func(t types.Type, addressable bool) fit {
		return c.derive(obj, t, addressable, far, left-1)
	})
	if f := c.deriveStep(obj, t, next); f.weight > 0 {
		return f
	}
	if addressable {
		return next.prefixed(types.NewPointer(t), "&")
	}
	return fit{}
}

// deriveStep returns the fit of what one call, element or dereference of a
// value of type t gives, as next finds it. A step applies to the name before
// those found for its result, and what cannot be written that way without
// parentheses is left out.
func (c *completer) deriveStep(obj types.Object, t types.Type, next deriver) fit {
	switch u := t.Underlying().(type) {
	case *types.Signature:
		if u.Results().Len() == 1 && c.callable(obj, u) {
			if f := next(u.Results().At(0).Type(), false); f.weight > 0 && !f.call {
				f.call = true
				return f
			}
		}
	case *types.Array:
		if f := next.element(u.Elem(), true, opIndex); f.weight > 0 {
			return f
		}
		return next.element(types.NewSlice(u.Elem()), false, opSlice)
	case *types.Slice:
		return next.element(u.Elem(), true, opIndex)
	case *types.Map:
		return next.element(u.Elem(), false, opIndex)
	case *types.Pointer:
		return next.prefixed(u.Elem(), "*")
	case *types.Chan:
		if u.Dir() != types.SendOnly {
			return next.prefixed(u.Elem(), "<-")
		}
	}
	return fit{}
}

// deriver finds how a value of a type, addressable or not, has the expected
// one.
type deriver func(t types.Type, addressable bool) fit

// element is what next finds for an element of type t, reached by op.
func (next deriver) element(t types.Type, addressable bool, op suffixOp) fit {
	f := next(t, addressable)
	if f.weight == 0 || f.call {
		return fit{}
	}
	f.suffix = append([]suffixOp{op}, f.suffix...)
	return f
}

// prefixed is what next finds for the type t that op gives, if that is
// written before a name alone.
func (next deriver) prefixed(t types.Type, op string) fit {
	f := next(t, false)
	if f.weight == 0 || f.call || len(f.suffix) > 0 {
		return fit{}
	}
	f.prefix += op
	return f
}

func isFuncType(t types.Type) bool {
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

// fitDirectly compares a value of type t with the expectation, without
// calling, addressing or indexing it.
func (c *completer) fitDirectly(obj types.Object, t types.Type, far bool) fit {
	e := &c.exp
	if e.convertTo != nil && types.ConvertibleTo(t, e.convertTo) {
		return fit{weight: fitDirect}
	}
	if !e.hasType() {
		// Nothing in particular is wanted: what the operators before the
		// cursor apply to fits, and so does what has the wanted shape.
		if len(e.mods) > 0 || e.kinds != 0 && kindsOf(t)&e.kinds != 0 {
			return fit{weight: fitDirect}
		}
		return fit{}
	}
	switch {
	case c.assignable(t, e.typ):
		return fit{weight: assignedWeight(obj, t, e.typ, far)}
	case e.spread && c.assignable(t, types.NewSlice(e.typ)):
		return fit{weight: fitDirect, spread: true}
	case !far && c.convertible(t, e.typ):
		return fit{weight: fitConverts, conv: e.typ}
	}
	return fit{}
}

// assignedWeight is the weight of obj, assignable as a value of type t to
// want: a constant with no type yet ranks below one that has it.
func assignedWeight(obj types.Object, t, want types.Type, far bool) float64 {
	switch {
	case !isUntypedType(t) || types.Identical(t, want) || obj == nil || obj.Parent() == types.Universe:
		return fitDirect
	case far:
		return fitFarConst
	}
	return fitUntyped
}

// convertible reports whether converting a value of type t to want is worth
// offering.
func (c *completer) convertible(t, want types.Type) bool {
	if len(c.exp.free) > 0 || isFuncType(t) {
		return false
	}
	if _, isParam := types.Unalias(t).(*types.TypeParam); isParam {
		return false
	}
	// An integer converts to the string of one rune, rarely what is meant.
	if isBasicOf(t, types.IsInteger) && isBasicOf(want, types.IsString) {
		return false
	}
	return types.ConvertibleTo(t, want)
}

func isBasicOf(t types.Type, info types.BasicInfo) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&info != 0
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

// resultsFit reports whether sig's results can be assigned to the assignees,
// the last of which takes all that are left if it is variadic. A nil assignee
// takes any type: the number of results still has to match, which is all a
// ":=" of new names says.
func (c *completer) resultsFit(sig *types.Signature) bool {
	assignees := c.exp.assignees
	last := len(assignees) - 1
	for i := range sig.Results().Len() {
		want := assignees[min(i, last)]
		if c.exp.variadicAssignees && i >= last {
			if slice, ok := want.(*types.Slice); ok {
				want = slice.Elem()
			}
		}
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
	k := shapeOf(t)
	if types.Implements(t, errorInterface) {
		k |= kindError
	}
	if types.Implements(t, stringerInterface) {
		k |= kindStringer
	}
	return k
}

var (
	errorInterface, _ = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	stringerInterface = types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, nil, "String", types.NewSignatureType(nil, nil, nil, nil,
			types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.String])), false)),
	}, nil).Complete()
)

// shapeOf returns the shapes of t's underlying type.
func shapeOf(t types.Type) typeKind {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return kindSlice | bytesKind(u.Elem())
	case *types.Array:
		return kindArray | bytesKind(u.Elem())
	case *types.Pointer:
		if _, ok := u.Elem().Underlying().(*types.Array); ok {
			return kindPointer | kindArray
		}
		return kindPointer
	case *types.Interface:
		return kindInterface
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

func bytesKind(elem types.Type) typeKind {
	if types.Identical(elem, types.Typ[types.Byte]) {
		return kindBytes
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
	if info&types.IsFloat != 0 {
		k |= kindFloat
	}
	if info&types.IsBoolean != 0 {
		k |= kindBool
	}
	return k
}
