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
	c := s.c
	name := obj.Name()
	// The typed text has to start the chain or the name (see deepMatch),
	// which is cheap to tell before anything else.
	if name == "_" || !hasPrefixFold(name, c.prefix) && !hasPrefixFold(node.chain, c.prefix) || s.settled(depth) {
		return
	}
	// Only a call without arguments can be written for the user, except of a
	// package's function, whose arguments the snippet holds.
	if isFuncObject(obj) && node.pkg == nil && !takesNothing(obj) {
		return
	}
	// Rating costs far more than telling that no rating would do.
	most := s.ceiling
	if obj.Exported() {
		most /= unexportedBonus
	}
	if !s.keeps(most * (1 - node.cost)) {
		return
	}
	cand := candidate{
		obj: obj, kind: kindForObject(obj),
		member: true, viaPackage: node.viaPackage,
	}
	// What has the expected type only once addressed, converted or indexed
	// is not looked for this far.
	if !c.weigh(&cand, base, addressable) || !cand.typed || cand.fit.prefix != "" || cand.fit.conv != nil || len(cand.fit.suffix) > 0 {
		return
	}
	cand.score *= 1 - node.cost
	if !s.keeps(cand.score) {
		return
	}
	cand.label = node.chain + name
	match := c.deepMatch(cand.label, name)
	if match == 0 {
		return
	}
	cand.score *= match
	if !s.keeps(cand.score) {
		s.cut = true
		return
	}
	c.penalizeDeprecated(&cand)
	// Of equal scores the one found first stays ahead, as gopls keeps it.
	at := len(s.top)
	for at > 0 && s.top[at-1].score < cand.score {
		at--
	}
	s.top = slices.Insert(s.top, at, cand)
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

// descend appends to next the node reaching what obj, a member of parent
// spelled name, leads to: its members, or those of its result if it is a
// method that takes nothing. A package's functions are not called to reach
// further: that would suggest running code nobody asked for.
func (s *deepSearch) descend(next []deepNode, parent *deepNode, obj types.Object, name string, addressable bool) []deepNode {
	var node deepNode
	switch o := obj.(type) {
	case *types.PkgName:
		node = deepNode{pkg: o.Imported(), viaPackage: true}
	case *types.Var:
		// Below the cursor, what a func type declares is not looked at.
		if o.Embedded() || parent.chain != "" && isFuncType(o.Type()) {
			return next
		}
		node = deepNode{t: o.Type(), addressable: addressable}
	case *types.Func:
		if parent.pkg != nil || !takesNothing(o) {
			return next
		}
		node = deepNode{t: o.Signature().Results().At(0).Type()}
		name += "()"
	default:
		return next
	}
	if s.c.hidden(obj) || node.pkg == nil && (!hasMembers(node.t) || parent.cycles(node.t)) {
		return next
	}
	node.cost = parent.cost + selectorCostOf(obj)
	if !s.keeps(s.ceiling * (1 - node.cost)) {
		return next // nothing through obj can rank among the best
	}
	node.chain = parent.chain + name + "."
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
