package langfeat

import (
	"go/types"
	"slices"
)

const (
	// maxDeepItems bounds the deep candidates offered, as gopls does: there
	// are far more than anyone would scroll through.
	maxDeepItems = 3
	// maxDeepDepth is the most selectors a deep candidate may add.
	maxDeepDepth = 3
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
	edits       []Edit // importing it
	from        string // the path edits import
}

// deepNode is a value or a package whose members the search has yet to look
// at.
type deepNode struct {
	chain       string // the expression reaching it, ending in "."
	t           types.Type
	pkg         *types.Package // set instead of t for a package
	addressable bool
	viaPackage  bool           // the chain starts at a package
	path        []types.Object // along chain, to stop cycles
	cost        float64        // the fraction of its score a member loses
	matched     int            // bytes of the typed text the chain holds in order
	edits       []Edit
	from        string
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
// at the cursor.
func (c *completer) collectDeep() {
	if c.opts.NoDeep {
		return
	}
	s := deepSearch{c: c, ceiling: stdScore * unexportedBonus, members: map[memberKey][]member{}}
	if c.expects() {
		s.ceiling *= typedFactor
	}
	var level []deepNode
	for i := range c.roots {
		root := &c.roots[i]
		level = s.descend(level, &deepNode{edits: root.edits, from: root.from}, root.obj, root.name, root.addressable)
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

// expects reports whether anything at the cursor can make one candidate fit
// better than another.
func (c *completer) expects() bool {
	e := &c.exp
	return e.wantType || e.hasType() || e.kinds != 0 || len(e.mods) > 0 || e.convertTo != nil || len(e.assignees) > 0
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
				s.c.addImplementingLiteral(tn, node.chain, node.edits)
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
		visit(m.obj, m.addressable, memberBase(m.obj))
	}
	return next
}

// visit rates obj, a member of node, and keeps it if it is among the best.
func (s *deepSearch) visit(node *deepNode, obj types.Object, addressable bool, base float64, depth int) {
	s.visits++
	c := s.c
	name := obj.Name()
	// The typed text has to fit in what the chain did not already hold,
	// which is cheap to tell before spelling the chain out.
	if name == "_" || advance(c.prefix, node.matched, name) != len(c.prefix) || s.settled(depth) || slices.Contains(node.path, obj) {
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
		member: true, viaPackage: node.viaPackage, edits: node.edits, from: node.from,
	}
	if !c.weigh(&cand, base, addressable) {
		return
	}
	cand.score *= 1 - node.cost
	if !s.keeps(cand.score) {
		return
	}
	cand.label = node.chain + name
	match := c.match(cand.label)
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

// descend appends to next the nodes reaching what obj, a member of parent
// spelled name, leads to: its members, and those of its result if it can be
// called without arguments.
func (s *deepSearch) descend(next []deepNode, parent *deepNode, obj types.Object, name string, addressable bool) []deepNode {
	switch o := obj.(type) {
	case *types.TypeName, *types.Builtin, *types.Nil, *types.Label:
		return next
	case *types.Var:
		if o.Embedded() {
			return next // its members are promoted already
		}
	}
	if obj.Type() == nil || s.c.hidden(obj) || slices.Contains(parent.path, obj) {
		return next
	}
	cost := parent.cost + selectorCostOf(obj)
	if !s.keeps(s.ceiling * (1 - cost)) {
		return next // nothing through obj can rank among the best
	}
	child := func(node deepNode) []deepNode {
		node.cost = cost
		s.extend(&node, parent, obj)
		return append(next, node)
	}
	label := parent.chain + name
	if pn, ok := obj.(*types.PkgName); ok {
		return child(deepNode{chain: label + ".", pkg: pn.Imported(), viaPackage: true})
	}
	sig, isFunc := obj.Type().Underlying().(*types.Signature)
	if isFunc && sig.Params().Len() == 0 && sig.Results().Len() == 1 && sig.TypeParams().Len() == 0 {
		if t := sig.Results().At(0).Type(); hasMembers(t) {
			next = child(deepNode{chain: label + "().", t: t})
		}
	}
	if t := obj.Type(); hasMembers(t) {
		next = child(deepNode{chain: label + ".", t: t, addressable: addressable})
	}
	return next
}

// extend completes node, reached from parent through obj.
func (s *deepSearch) extend(node, parent *deepNode, obj types.Object) {
	node.path = append(slices.Clip(parent.path), obj)
	node.edits, node.from = parent.edits, parent.from
	node.viaPackage = node.viaPackage || parent.viaPackage
	node.matched = advance(s.c.prefix, parent.matched, node.chain[len(parent.chain):])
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

// leadsFurther reports whether the deep search can reach anything through
// obj.
func leadsFurther(obj types.Object) bool {
	switch obj.(type) {
	case *types.TypeName, *types.Builtin, *types.Nil, *types.Label:
		return false
	case *types.PkgName:
		return true
	}
	t := obj.Type()
	if t == nil {
		return false
	}
	if sig, ok := t.Underlying().(*types.Signature); ok {
		return sig.Results().Len() == 1 && hasMembers(sig.Results().At(0).Type())
	}
	return hasMembers(t)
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
