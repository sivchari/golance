package langfeat

import (
	"cmp"
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"time"
)

const (
	// defaultDeepBudget bounds the deep search, which is a convenience that
	// must not be what a completion request waits on.
	defaultDeepBudget = 5 * time.Millisecond
	// deepDepth is the number of selectors a deep candidate may add, so
	// "a.b.c" is the longest.
	deepDepth = 2
	// maxDeepItems bounds the deep candidates offered: there are usually
	// far more than anyone would scroll through.
	maxDeepItems = 3
)

// deepNode is a value whose members the deep search has yet to visit.
type deepNode struct {
	chain       string // the expression reaching it, ending in "."
	t           types.Type
	addressable bool
	pkg         *types.PkgName // set instead of t for a package
	depth       int
	seen        []types.Type // types along chain, to stop cycles
}

// collectDeep adds candidates of the form "a.b" and "a.b.c" that yield the
// expected type. Without an expected type nearly everything would qualify,
// so it then adds nothing.
func (c *completer) collectDeep() {
	budget := c.opts.DeepBudget
	if budget == 0 {
		budget = defaultDeepBudget
	}
	if budget < 0 || c.exp.wantType || !c.exp.hasType() && c.exp.kinds == 0 || c.exp.kinds&kindFunc != 0 {
		return
	}
	if len(c.exp.mods) > 0 || isAny(c.exp.typ) {
		return // nearly every chain would do
	}
	deadline := time.Now().Add(budget)

	queue := c.deepRoots()
	var found []candidate
	visited := 0
	for i := 0; i < len(queue); i++ {
		visited++
		if visited%16 == 0 && (c.ctx.Err() != nil || time.Now().After(deadline)) {
			c.incomplete = true
			break
		}
		node := queue[i]
		queue, found = c.expand(queue, found, &node)
	}

	slices.SortStableFunc(found, func(a, b candidate) int {
		if n := cmp.Compare(b.score, a.score); n != 0 {
			return n
		}
		return strings.Compare(a.label, b.label)
	})
	if len(found) > maxDeepItems {
		found = found[:maxDeepItems]
		c.incomplete = true
	}
	c.candidates = append(c.candidates, found...)
}

// deepRoots returns the values the deep search starts from: the members of a
// selector's base, or else the variables and imported packages in scope.
func (c *completer) deepRoots() []deepNode {
	if sel, ok := selectorOf(c.view.path); ok {
		return c.selectorRoots(sel)
	}
	var roots []deepNode
	excluded := c.declaredHere()
	for s := c.scope; s != nil && s != types.Universe; s = s.Parent() {
		for _, name := range s.Names() {
			declared, obj := c.lookup(name)
			if declared != s || excluded[obj] || name == "_" || c.hidden(obj) {
				continue
			}
			switch o := obj.(type) {
			case *types.Var:
				roots = append(roots, deepNode{chain: name + ".", t: o.Type(), addressable: true})
			case *types.PkgName:
				roots = append(roots, deepNode{chain: name + ".", pkg: o})
			}
		}
	}
	return roots
}

// selectorRoots returns the fields of sel's base.
func (c *completer) selectorRoots(sel *ast.SelectorExpr) []deepNode {
	if _, isPkg := c.objectOf(sel.X).(*types.PkgName); isPkg {
		return nil
	}
	t := c.typeOf(sel.X)
	if t == nil {
		return nil
	}
	var roots []deepNode
	for _, m := range c.members(t, c.addressable(sel.X)) {
		if v, ok := m.obj.(*types.Var); ok && !v.Embedded() {
			roots = append(roots, deepNode{chain: v.Name() + ".", t: v.Type(), addressable: m.addressable, seen: []types.Type{t}})
		}
	}
	return roots
}

// expand visits the members of node, appending the fitting ones to found and
// those worth searching further to queue.
func (c *completer) expand(queue []deepNode, found []candidate, node *deepNode) ([]deepNode, []candidate) {
	visit := func(obj types.Object, addressable bool, penalty float64) {
		if _, isType := obj.(*types.TypeName); isType || c.hidden(obj) {
			return
		}
		if cand, ok := c.deepCandidate(node, obj, addressable); ok {
			cand.score *= penalty
			found = append(found, cand)
		}
		if next, ok := nextNode(node, obj, addressable); ok {
			queue = append(queue, next)
		}
	}

	if node.pkg != nil {
		scope := node.pkg.Imported().Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if !obj.Exported() {
				continue
			}
			// A package's members crowd out nearer candidates, its untyped
			// constants most of all.
			penalty := 1.0
			if isUntypedType(obj.Type()) {
				penalty = 0.5
			}
			visit(obj, isVariable(obj), penalty)
		}
		return queue, found
	}

	node.seen = append(slices.Clip(node.seen), node.t)
	for _, m := range c.members(node.t, node.addressable) {
		if v, ok := m.obj.(*types.Var); ok && v.Embedded() {
			continue // its members are already promoted
		}
		visit(m.obj, m.addressable, 1)
	}
	return queue, found
}

// deepCandidate returns obj, reached through node, as a candidate if it
// matches the typed text and fits the expected type as written.
func (c *completer) deepCandidate(node *deepNode, obj types.Object, addressable bool) (candidate, bool) {
	// Only a call without arguments can be written for the user, except for
	// a package's function, whose arguments the call snippet holds.
	if isFuncObject(obj) && node.pkg == nil && !takesNothing(obj) {
		return candidate{}, false
	}
	label := node.chain + obj.Name()
	match := c.deepMatch(label, obj.Name())
	if match == 0 {
		return candidate{}, false
	}
	f := c.fitValue(obj, obj.Type(), addressable)
	if f.weight == 0 || f.prefix != "" || f.conv != nil {
		return candidate{}, false
	}
	score := stdScore * match * typedFactor * f.weight * (1 - float64(node.depth+1)/10)
	if f.call {
		score *= 0.9
	}
	if !obj.Exported() {
		score *= 1.02
	}
	cand := candidate{obj: obj, label: label, kind: kindForObject(obj), score: score, typed: true, fit: f, member: true}
	c.penalizeDeprecated(&cand)
	return cand, true
}

// deepMatch rates a deep candidate, spelled label and ending in name. The
// typed text has to start either: scattered matches would let nearly any
// chain in.
func (c *completer) deepMatch(label, name string) float64 {
	for _, s := range []string{label, name} {
		if m := matchScore(c.prefix, s); m >= foldPrefixScore {
			return m
		}
	}
	return 0
}

// isAny reports whether t is an interface every type satisfies.
func isAny(t types.Type) bool {
	if t == nil {
		return false
	}
	iface, ok := t.Underlying().(*types.Interface)
	return ok && iface.Empty()
}

// takesNothing reports whether obj is a function of no arguments and one
// result.
func takesNothing(obj types.Object) bool {
	sig, ok := obj.Type().Underlying().(*types.Signature)
	return ok && sig.Params().Len() == 0 && sig.Results().Len() == 1
}

// nextNode returns the node reaching the members of obj, if the search may
// continue through it.
func nextNode(node *deepNode, obj types.Object, addressable bool) (deepNode, bool) {
	if node.depth+1 >= deepDepth {
		return deepNode{}, false
	}
	next := deepNode{depth: node.depth + 1, seen: node.seen}
	sig, isFunc := obj.Type().Underlying().(*types.Signature)
	label := node.chain + obj.Name()
	switch {
	case !isFunc:
		next.chain, next.t, next.addressable = label+".", obj.Type(), addressable
	case isFuncObject(obj) && node.pkg == nil && takesNothing(obj):
		// Package-level functions are not called to reach further: that
		// would suggest running code nobody asked for.
		next.chain, next.t = label+"().", sig.Results().At(0).Type()
	default:
		return deepNode{}, false
	}
	cycle := slices.ContainsFunc(node.seen, func(t types.Type) bool { return types.Identical(t, next.t) })
	return next, !cycle
}
