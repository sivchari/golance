package langfeat

import (
	"go/types"
	"slices"
)

const (
	// maxDeepItems bounds the deep candidates offered, as gopls does: there
	// are far more than anyone would scroll through.
	maxDeepItems = 3
	// maxDeepDepth is the most selectors a deep candidate adds to the name at
	// the cursor, so that "a.b.c" is the longest.
	maxDeepDepth = 2
	// maxDeepVisits bounds the members one request looks at, so that a
	// position with nothing to find costs a bounded time and is answered
	// alike on every machine.
	maxDeepVisits = 40000
)

// A deep candidate loses a fraction of its score for every selector it adds,
// as in gopls: a little less through an unexported name, and a little more
// through a function.
const (
	selectorCost      = 0.1
	unexportedRebate  = 0.01
	functionSurcharge = 0.01
)

// deepRoot is a candidate at the cursor whose members can be reached.
type deepRoot struct {
	obj         types.Object
	name        string
	addressable bool
}

// deepNode is a value or a package whose members the search has yet to look
// at.
type deepNode struct {
	chain       string // the expression reaching it, ending in "."
	t           types.Type
	pkg         *types.Package // set instead of t for a package
	addressable bool
	viaPackage  bool         // the chain starts at a package
	seen        []types.Type // the types along chain, to stop cycles
	cost        float64      // the fraction of its score a member loses
}

// memberKey identifies one computation of a type's members.
type memberKey struct {
	t           types.Type
	addressable bool
}

// deepSearch looks for the best candidates of the form "a.b" and "a.b().c",
// breadth first, and no further than one could still rank among them.
type deepSearch struct {
	c       *completer
	ceiling float64     // the most a candidate can score before its cost
	top     []candidate // the best found, best first
	members map[memberKey][]member
	visits  int
	// cut reports that candidates may be missing from top.
	cut bool
}

// collectDeep adds the best candidates reached through the members of those
// at the cursor that yield what is expected. base is the type whose members
// those at the cursor are, if it follows a selector.
func (c *completer) collectDeep(base ...types.Type) {
	if c.opts.NoDeep || !c.exp.narrows() {
		return
	}
	s := deepSearch{c: c, ceiling: typedFactor * stdScore * unexportedBonus * exactScore, members: map[memberKey][]member{}}
	var level []deepNode
	for i := range c.roots {
		root := &c.roots[i]
		level = s.descend(level, &deepNode{seen: base}, root.obj, root.name, root.addressable)
	}
	for depth := 1; depth <= maxDeepDepth && len(level) > 0 && !s.settled(depth); depth++ {
		var next []deepNode
		for i := range level {
			if s.visits > maxDeepVisits || c.ctx.Err() != nil {
				s.cut, next = true, nil
				break
			}
			next = s.expand(next, &level[i], depth)
		}
		level = next
	}
	c.candidates = append(c.candidates, s.top...)
	c.incomplete = c.incomplete || s.cut || len(s.top) == maxDeepItems
}

// narrows reports whether the expectation says enough of a value to look for
// one behind others: where anything would do, nearly every chain would.
func (e *expectation) narrows() bool {
	if e.wantType || !e.hasType() && e.kinds == 0 {
		return false
	}
	return e.kinds&kindFunc == 0 && len(e.mods) == 0 && !isAny(e.typ)
}

// isAny reports whether t is an interface every type satisfies.
func isAny(t types.Type) bool {
	if t == nil {
		return false
	}
	iface, ok := t.Underlying().(*types.Interface)
	return ok && iface.Empty()
}

// settled reports whether no candidate adding depth selectors or more can
// still be among the best.
func (s *deepSearch) settled(depth int) bool {
	bound := s.ceiling * (1 - float64(depth)*(selectorCost-unexportedRebate))
	return len(s.top) == maxDeepItems && s.top[maxDeepItems-1].score >= bound
}

// keeps reports whether a candidate scoring score would be among the best.
func (s *deepSearch) keeps(score float64) bool {
	return len(s.top) < maxDeepItems || score > s.top[maxDeepItems-1].score
}

// expand rates the members of node, depth selectors from the cursor, and
// appends to next those to look into after.
func (s *deepSearch) expand(next []deepNode, node *deepNode, depth int) []deepNode {
	visit := func(obj types.Object, addressable bool, base float64) {
		s.visit(node, obj, addressable, base, depth)
		if depth < maxDeepDepth && !s.settled(depth+1) {
			next = s.descend(next, node, obj, obj.Name(), addressable)
		}
	}
	if node.pkg != nil {
		for _, obj := range packageObjects(node.pkg) {
			if !obj.Exported() {
				continue
			}
			visit(obj, isVariable(obj), stdScore)
			if tn, ok := obj.(*types.TypeName); ok {
				s.c.addImplementingLiteral(tn, node.chain)
			}
		}
		return next
	}
	key := memberKey{node.t, node.addressable}
	members, ok := s.members[key]
	if !ok {
		members = s.c.members(node.t, node.addressable)
		// Methods come first, as gopls looks through them before the fields.
		slices.SortStableFunc(members, compareMembers)
		s.members[key] = members
	}
	for _, m := range members {
		if v, ok := m.obj.(*types.Var); ok && v.Embedded() {
			continue // its members are promoted already
		}
		visit(m.obj, m.addressable, memberBase(m.obj))
	}
	return next
}

// visit rates obj, a member of node, and keeps it if it is among the best.
func (s *deepSearch) visit(node *deepNode, obj types.Object, addressable bool, base float64, depth int) {
	s.visits++
	// Rating costs far more than telling that no rating would do.
	if s.settled(depth) || !s.mayKeep(node, obj) {
		return
	}
	if cand, ok := s.rate(node, obj, addressable, base); ok {
		s.keep(&cand)
	}
}

// mayKeep reports whether obj, a member of node, could be kept at all, as far
// as its name and its kind tell.
func (s *deepSearch) mayKeep(node *deepNode, obj types.Object) bool {
	name := obj.Name()
	// The typed text has to start the chain or the name (see deepMatch).
	if name == "_" || !hasPrefixFold(name, s.c.prefix) && !hasPrefixFold(node.chain, s.c.prefix) {
		return false
	}
	// Only a call without arguments can be written for the user, except of a
	// package's function, whose arguments the snippet holds.
	if isFuncObject(obj) && node.pkg == nil && !takesNothing(obj) {
		return false
	}
	most := s.ceiling
	if obj.Exported() {
		most /= unexportedBonus
	}
	return s.keeps(most * (1 - node.cost))
}

// rate returns obj, reached through node, as a candidate, and reports whether
// it yields what is expected and would be among the best.
func (s *deepSearch) rate(node *deepNode, obj types.Object, addressable bool, base float64) (candidate, bool) {
	cand := candidate{
		obj: obj, kind: kindForObject(obj),
		member: true, viaPackage: node.viaPackage,
	}
	if !s.c.weigh(&cand, base, addressable) || !cand.fitsAsWritten() {
		return cand, false
	}
	cand.score *= 1 - node.cost
	if !s.keeps(cand.score) {
		return cand, false
	}
	cand.label = node.chain + obj.Name()
	match := s.c.deepMatch(cand.label, obj.Name())
	if match == 0 {
		return cand, false
	}
	cand.score *= match
	if !s.keeps(cand.score) {
		s.cut = true
		return cand, false
	}
	return cand, true
}

// fitsAsWritten reports whether c has the expected type without being
// addressed, dereferenced, converted or indexed, which is not looked for
// behind other candidates.
func (c *candidate) fitsAsWritten() bool {
	return c.typed && c.fit.prefix == "" && c.fit.conv == nil && len(c.fit.suffix) == 0
}

// keep puts cand among the best.
func (s *deepSearch) keep(cand *candidate) {
	s.c.penalizeDeprecated(cand)
	// Of equal scores the one found first stays ahead, as gopls keeps it.
	at := len(s.top)
	for at > 0 && s.top[at-1].score < cand.score {
		at--
	}
	s.top = slices.Insert(s.top, at, *cand)
	if len(s.top) > maxDeepItems {
		s.top, s.cut = s.top[:maxDeepItems], true
	}
}

// deepMatch rates a deep candidate, spelled label and ending in name. The
// typed text has to start either: scattered matches would let nearly any
// chain in.
func (c *completer) deepMatch(label, name string) float64 {
	for _, s := range []string{label, name} {
		if hasPrefixFold(s, c.prefix) {
			return c.match(s)
		}
	}
	return 0
}

// takesNothing reports whether obj is a function of no arguments and one
// result.
func takesNothing(obj types.Object) bool {
	sig, ok := obj.Type().Underlying().(*types.Signature)
	return ok && sig.Params().Len() == 0 && sig.Results().Len() == 1 && sig.TypeParams().Len() == 0
}

// stepThrough returns the node that obj, a member of parent, leads to: its
// members, or those of its result if it is a method that takes nothing, which
// is then written with call after its name. ok is false if it leads nowhere. A
// package's functions are not called to reach further: that would suggest
// running code nobody asked for.
func stepThrough(parent *deepNode, obj types.Object, addressable bool) (node deepNode, call string, ok bool) {
	switch o := obj.(type) {
	case *types.PkgName:
		return deepNode{pkg: o.Imported(), viaPackage: true}, "", true
	case *types.Var:
		// Below the cursor, what a func type declares is not looked at.
		if o.Embedded() || parent.chain != "" && isFuncType(o.Type()) {
			break
		}
		return deepNode{t: o.Type(), addressable: addressable}, "", true
	case *types.Func:
		if parent.pkg != nil || !takesNothing(o) {
			break
		}
		return deepNode{t: o.Signature().Results().At(0).Type()}, "()", true
	}
	return deepNode{}, "", false
}

// descend appends to next the node reaching what obj, a member of parent
// spelled name, leads to (see stepThrough).
func (s *deepSearch) descend(next []deepNode, parent *deepNode, obj types.Object, name string, addressable bool) []deepNode {
	node, call, ok := stepThrough(parent, obj, addressable)
	if !ok || s.c.hidden(obj) || node.pkg == nil && (!hasMembers(node.t) || parent.cycles(node.t)) {
		return next
	}
	node.cost = parent.cost + selectorCostOf(obj)
	if !s.keeps(s.ceiling * (1 - node.cost)) {
		return next // nothing through obj can rank among the best
	}
	node.chain = parent.chain + name + call + "."
	node.viaPackage = node.viaPackage || parent.viaPackage
	node.seen = parent.seen
	if node.t != nil {
		node.seen = append(slices.Clip(parent.seen), node.t)
	}
	return append(next, node)
}

// cycles reports whether reaching a value of type t through n would only go
// round: what follows the cursor's own selector is looked into whatever its
// type.
func (n *deepNode) cycles(t types.Type) bool {
	return n.chain != "" && slices.ContainsFunc(n.seen, func(s types.Type) bool { return types.Identical(s, t) })
}

// selectorCostOf is the fraction of its score a candidate loses for going
// through obj.
func selectorCostOf(obj types.Object) float64 {
	cost := selectorCost
	if !obj.Exported() {
		cost -= unexportedRebate
	}
	if isFuncType(obj.Type()) {
		cost += functionSurcharge
	}
	return cost
}

// hasMembers reports whether a value of type t may have fields or methods.
func hasMembers(t types.Type) bool {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if named, ok := types.Unalias(t).(*types.Named); ok && named.NumMethods() > 0 {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		return u.NumFields() > 0
	case *types.Interface:
		return u.NumMethods() > 0
	}
	return false
}
