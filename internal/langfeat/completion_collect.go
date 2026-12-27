package langfeat

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"math"
	"slices"
	"strings"
)

// Base scores. A candidate fitting the expected type scores typedFactor
// times its base, so fitting outweighs every other consideration.
const (
	lowScore    = 0.01
	stdScore    = 1.0
	highScore   = 10.0
	typedFactor = 10.0
	// fieldScore ranks a field just behind a method.
	fieldScore   = stdScore - 0.01
	literalScore = highScore / 2
	// depthFactor ranks what an outer node declares below what an inner one
	// does.
	depthFactor = 0.99
	// unexportedBonus favors unexported names, which are nearer at hand.
	unexportedBonus = 1.1
	// methodCallFactor ranks calling a method below naming a value, and
	// indexFactor an element below the value itself.
	methodCallFactor = 0.9
	indexFactor      = 0.9
	// deprecatedFactor puts deprecated candidates after all others.
	deprecatedFactor = 1e-4
)

// candidate is one completion candidate before it is formatted.
type candidate struct {
	obj   types.Object // nil for synthesized candidates
	label string
	kind  CompletionKind
	score float64
	// typed reports that the candidate fits the expected type.
	typed      bool
	deprecated bool
	// ordered marks a candidate kept in declaration order, however much it
	// is used.
	ordered bool
	fit     fit
	edits   []Edit
	// insert overrides label as the inserted text.
	insert  string
	snippet bool
	filter  string
	detail  string
	// member marks a candidate reached through a selector, where an
	// operator goes before the selector's base.
	member bool
	// viaPackage marks a candidate reached through a package's members.
	viaPackage bool
	// from is the path of the package that accepting the candidate imports.
	from string
}

// isSlice reports whether the candidate's value is a slice.
func (c *candidate) isSlice() bool {
	if c.obj == nil || c.obj.Type() == nil {
		return false
	}
	_, ok := c.obj.Type().Underlying().(*types.Slice)
	return ok
}

// addObject adds obj as a candidate under label if the typed text matches
// it. base ranks it among candidates that fit equally well.
func (c *completer) addObject(obj types.Object, label string, base float64, addressable bool) *candidate {
	match := c.match(label)
	if match == 0 || obj.Name() == "_" {
		return nil
	}
	cand := candidate{obj: obj, label: label, kind: kindForObject(obj)}
	if !c.weigh(&cand, base, addressable) {
		return nil
	}
	c.penalizeDeprecated(&cand)
	cand.score *= match
	c.candidates = append(c.candidates, cand)
	return &c.candidates[len(c.candidates)-1]
}

// weigh rates cand but for how well its label matches the typed text, and
// reports whether it may appear at the cursor at all.
func (c *completer) weigh(cand *candidate, base float64, addressable bool) bool {
	if c.hidden(cand.obj) {
		return false
	}
	cand.score = base
	if c.exp.wantType {
		if !c.scoreTypeName(cand) {
			return false
		}
	} else {
		c.scoreValue(cand, addressable)
	}
	c.weighObject(cand)
	return true
}

// scoreTypeName rates cand for a position naming a type, and reports whether
// it may appear there at all.
func (c *completer) scoreTypeName(cand *candidate) bool {
	switch cand.obj.(type) {
	case *types.PkgName:
		return true // on the way to a type
	case *types.TypeName:
	default:
		return false
	}
	op, ok := c.fitType(cand.obj.Type())
	if !ok {
		// Types that would not compile are left out.
		return c.exp.kinds == 0 && c.exp.assertableFrom == nil
	}
	cand.score *= typedFactor
	cand.typed = c.exp.constrainsTypes()
	cand.fit.prefix = op
	return true
}

// scoreValue rates cand for a position taking a value, deciding how it has
// to be written there.
func (c *completer) scoreValue(cand *candidate, addressable bool) {
	if _, isType := cand.obj.(*types.TypeName); isType {
		return // a value only through a conversion or a literal
	}
	cand.fit = c.fitValue(cand.obj, cand.obj.Type(), addressable, cand.viaPackage)
	switch {
	case cand.fit.weight > 0:
		cand.score *= typedFactor * cand.fit.weight
		cand.typed = true
	case cand.fit.short:
		cand.score /= 2
	}
	if !cand.typed && isFuncObject(cand.obj) {
		cand.fit.call = true
	}
	if slices.Contains(cand.fit.suffix, opIndex) {
		cand.score *= indexFactor
	}
}

// weighObject applies to cand what does not depend on the expected type, but
// for deprecation: see penalizeDeprecated.
func (c *completer) weighObject(cand *candidate) {
	obj := cand.obj
	if cand.fit.call && cand.kind == KindMethod {
		cand.score *= methodCallFactor
	}
	if !obj.Exported() && obj.Parent() != types.Universe {
		cand.score *= unexportedBonus
	}
	if c.exp.used[obj] {
		cand.score *= 0.1
	}
}

// penalizeDeprecated marks and demotes a deprecated candidate. Telling can
// mean reading the package that declares it, so it is asked only of what can
// still be offered.
func (c *completer) penalizeDeprecated(cand *candidate) {
	if c.isDeprecated(cand.obj) {
		cand.deprecated = true
		cand.score *= deprecatedFactor
	}
}

func isFuncObject(obj types.Object) bool {
	switch obj.(type) {
	case *types.Func, *types.Builtin:
		return true
	}
	return false
}

// scopeScores returns the score of what each scope declares, from the one at
// the cursor outward: as gopls ranks them, by how many nodes of the syntax
// lie between the cursor and the one opening the scope.
func (c *completer) scopeScores() []float64 {
	path := c.view.path
	var nodes []int
	for i, n := range path {
		switch n := n.(type) {
		case *ast.File, *ast.FuncDecl, *ast.FuncLit, *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt,
			*ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.CaseClause, *ast.CommClause:
			nodes = append(nodes, i)
		case *ast.TypeSpec:
			if n.TypeParams != nil {
				nodes = append(nodes, i)
			}
		case *ast.BlockStmt:
			if i+1 < len(path) {
				switch path[i+1].(type) {
				case *ast.FuncDecl, *ast.FuncLit, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
					continue // no scope of its own
				}
			}
			nodes = append(nodes, i)
		}
	}
	// The package's scope and the universe's lie beyond the file.
	nodes = append(nodes, len(path), len(path)+1)

	var scopes int
	for s := c.scope; s != nil; s = s.Parent() {
		scopes++
	}
	// Paired from the outside, so that a scope only one of the two knows of
	// is an inner one.
	scores := make([]float64, scopes)
	for i := range scores {
		scores[i] = math.Pow(depthFactor, float64(nodes[max(len(nodes)-scopes+i, 0)]))
	}
	return scores
}

// collectLexical adds the objects visible at the cursor.
func (c *completer) collectLexical() {
	excluded := c.declaredHere()
	inConst := c.inConstDecl()
	seen := map[string]bool{}
	scores := c.scopeScores()
	for s, level := c.scope, 0; s != nil; s, level = s.Parent(), level+1 {
		if c.ctx.Err() != nil {
			return
		}
		names := s.Names()
		// A package scope holds thousands: growing by doubling copies them
		// all again and again.
		c.candidates = slices.Grow(c.candidates, len(names))
		for _, name := range names {
			if seen[name] {
				continue
			}
			// Declared later in this scope, or shadowed by an inner one.
			declared, obj := c.lookup(name)
			if declared != s {
				continue
			}
			seen[name] = true
			if excluded[obj] {
				continue
			}
			if s == types.Universe && !c.offerUniverse(name, inConst) {
				continue
			}
			if name == "init" {
				if _, ok := obj.(*types.Func); ok {
					continue
				}
			}
			base := scores[level]
			if name == nilName && s == types.Universe {
				base /= 2
			}
			c.addVisible(obj, name, base)
		}
	}
	c.addExpectedPackage(seen)
	c.collectTypeConstants()
	c.collectTypeLiteralNames()
}

// addVisible adds obj, visible at the cursor as name, and keeps it for the
// deep search if that can reach anything through it.
func (c *completer) addVisible(obj types.Object, name string, base float64) {
	c.addObject(obj, name, base, isVariable(obj))
	if leadsFurther(obj) {
		c.roots = append(c.roots, deepRoot{obj: obj, name: name, addressable: isVariable(obj)})
	}
}

// addExpectedPackage adds the package of the expected type if the file does
// not import it, so that what it declares can be reached. seen holds the
// names that already mean something here.
func (c *completer) addExpectedPackage(seen map[string]bool) {
	t := c.exp.typ
	if t == nil {
		return
	}
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return
	}
	pkg := named.Obj().Pkg()
	if pkg == nil || pkg == c.pkg || seen[pkg.Name()] || !canImport(c.pkg.Path(), pkg.Path()) {
		return
	}
	if _, imported := c.imports[pkg.Path()]; imported {
		return
	}
	edits, ok := c.importEdits(pkg)
	if !ok {
		return
	}
	// The file does not import pkg, so it may hold only what was referred to.
	obj := types.NewPkgName(token.NoPos, c.pkg, pkg.Name(), c.cp.Complete(pkg))
	if cand := c.addObject(obj, pkg.Name(), stdScore, false); cand != nil {
		cand.edits = edits
	}
	c.roots = append(c.roots, deepRoot{obj: obj, name: pkg.Name(), edits: edits, from: pkg.Path()})
}

func isVariable(obj types.Object) bool {
	_, ok := obj.(*types.Var)
	return ok
}

func (c *completer) offerUniverse(name string, inConst bool) bool {
	switch name {
	case "iota":
		return inConst
	case "comparable":
		return c.exp.wantType
	}
	return true
}

func (c *completer) inConstDecl() bool {
	for _, n := range c.view.path {
		if d, ok := n.(*ast.GenDecl); ok {
			return d.Tok == token.CONST
		}
	}
	return false
}

// declaredHere returns the package-level objects the declaration around the
// cursor introduces, which its own initializer cannot refer to.
func (c *completer) declaredHere() map[types.Object]bool {
	out := map[types.Object]bool{}
	for _, n := range c.view.path {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, name := range spec.Names {
			if obj := c.pkg.Scope().Lookup(name.Name); obj != nil && c.scope.Parent() != nil {
				if _, found := c.lookup(name.Name); found == obj && !c.inFuncBody() {
					out[obj] = true
				}
			}
		}
	}
	return out
}

// collectTypeConstants adds, qualified, the constants of an expected type
// declared in another package: the values most likely wanted there, which no
// scope lists.
func (c *completer) collectTypeConstants() {
	if c.exp.wantType || c.exp.typ == nil || len(c.exp.mods) > 0 {
		return
	}
	named, ok := types.Unalias(c.exp.typ).(*types.Named)
	if !ok {
		return
	}
	pkg := named.Obj().Pkg()
	if pkg == nil || pkg == c.pkg || !canImport(c.pkg.Path(), pkg.Path()) {
		return
	}
	consts := constantsOf(c.cp.Complete(pkg), c.exp.typ)
	name, ok := c.packageName(pkg)
	if !ok || len(consts) == 0 {
		return
	}
	edits, ok := c.importEdits(pkg)
	if !ok {
		return
	}
	for _, k := range consts {
		if !k.Exported() {
			continue
		}
		label := k.Name()
		if name != "" {
			label = name + "." + label
		}
		if cand := c.addObject(k, label, stdScore*depthFactor, false); cand != nil {
			cand.edits = edits
		}
	}
}

// packageName returns the qualifier that names pkg at the cursor. ok is
// false if something else there has that name.
func (c *completer) packageName(pkg *types.Package) (name string, ok bool) {
	name = c.qualifier(pkg)
	if name == "" {
		return "", true // dot-imported
	}
	_, obj := c.lookup(name)
	if obj == nil {
		return name, true
	}
	pn, isPkg := obj.(*types.PkgName)
	return name, isPkg && pn.Imported().Path() == pkg.Path()
}

// collectSelector adds what can follow "sel.X.".
func (c *completer) collectSelector(sel *ast.SelectorExpr) {
	if pn, ok := c.objectOf(sel.X).(*types.PkgName); ok {
		scope := pn.Imported().Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if !obj.Exported() {
				continue
			}
			c.addMember(obj, stdScore, isVariable(obj))
			if tn, ok := obj.(*types.TypeName); ok {
				c.addImplementingLiteral(tn, "", nil)
			}
		}
		c.collectDeep()
		return
	}
	t := c.typeOf(sel.X)
	if t == nil {
		// Possibly a package that is not imported yet: see Unimported.
		c.unimported = true
		return
	}
	if c.isTypeExpr(sel.X) {
		c.collectMethodExpr(t)
		return
	}
	members := c.members(t, c.addressable(sel.X))
	// Methods come first, as gopls looks through them before the fields.
	slices.SortStableFunc(members, compareMembers)
	for _, m := range members {
		c.addMember(m.obj, memberBase(m.obj), m.addressable)
	}
	c.collectPostfix(sel, t)
	c.collectDeep()
	c.collectStatements()
}

// compareMembers orders methods before fields.
func compareMembers(a, b member) int {
	return cmp.Compare(memberBase(b.obj), memberBase(a.obj))
}

// memberBase ranks a method or a field selected on a value.
func memberBase(obj types.Object) float64 {
	if _, ok := obj.(*types.Var); ok {
		return fieldScore
	}
	return stdScore
}

// addMember adds obj, reached through the selector at the cursor, and notes
// that its own members can be searched.
func (c *completer) addMember(obj types.Object, base float64, addressable bool) {
	if cand := c.addObject(obj, obj.Name(), base, addressable); cand != nil {
		cand.member = true
	}
	c.roots = append(c.roots, deepRoot{obj: obj, name: obj.Name(), addressable: addressable})
}

// collectMethodExpr adds the methods usable as "T.method".
func (c *completer) collectMethodExpr(t types.Type) {
	ms := types.NewMethodSet(t)
	for method := range ms.Methods() {
		obj := method.Obj()
		if !obj.Exported() && obj.Pkg() != c.pkg {
			continue
		}
		match := c.match(obj.Name())
		if match == 0 || c.hidden(obj) {
			continue
		}
		// A method expression is a value, never a call of the method.
		c.candidates = append(c.candidates, candidate{
			obj: obj, label: obj.Name(), kind: KindMethod, score: stdScore * match, member: true,
		})
	}
}

// addressable reports whether the view's expression e denotes a variable, so
// that pointer methods of its type can be called.
func (c *completer) addressable(e ast.Expr) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		_, ok := c.objectOf(x).(*types.Var)
		return ok
	case *ast.SelectorExpr:
		if pn, ok := c.objectOf(x.X).(*types.PkgName); ok {
			_, isVar := pn.Imported().Scope().Lookup(x.Sel.Name).(*types.Var)
			return isVar
		}
		if t := c.typeOf(x.X); t != nil {
			if _, ok := t.Underlying().(*types.Pointer); ok {
				return true
			}
		}
		return c.addressable(x.X)
	case *ast.IndexExpr:
		t := c.typeOf(x.X)
		if t == nil {
			return false
		}
		switch t.Underlying().(type) {
		case *types.Slice, *types.Pointer:
			return true
		case *types.Array:
			return c.addressable(x.X)
		}
		return false
	case *ast.StarExpr:
		return true
	}
	return false
}

// member is a field or method selectable on a value.
type member struct {
	obj         types.Object
	depth       int // levels of embedding it was promoted through
	addressable bool
}

// members returns the fields and methods selectable on a value of type t,
// promoted ones included, as the language resolves them: ambiguous and
// inaccessible names are left out, and pointer methods require an
// addressable value or a pointer.
func (c *completer) members(t types.Type, addressable bool) []member {
	var names []string
	seenName := map[string]bool{}
	add := func(name string) {
		if !seenName[name] {
			seenName[name] = true
			names = append(names, name)
		}
	}

	seenType := map[types.Type]bool{}
	queue := []types.Type{t}
	for len(queue) > 0 {
		typ := queue[0]
		queue = queue[1:]
		st := underlyingStruct(typ)
		if st == nil || seenType[st] {
			continue
		}
		seenType[st] = true
		for f := range st.Fields() {
			add(f.Name())
			if f.Embedded() {
				queue = append(queue, f.Type())
			}
		}
	}
	for _, name := range methodNames(t) {
		add(name)
	}

	_, isPointer := t.Underlying().(*types.Pointer)
	out := make([]member, 0, len(names))
	for _, name := range names {
		obj, index, indirect := types.LookupFieldOrMethod(t, addressable, c.pkg, name)
		if obj == nil {
			continue
		}
		out = append(out, member{obj: obj, depth: len(index) - 1, addressable: addressable || isPointer || indirect})
	}
	return out
}

// methodNames returns the names in the method set of t, or of *t if that
// has more, in the order of the method set.
func methodNames(t types.Type) []string {
	if named, ok := declaresAllItsMethods(t); ok {
		// Reading them off the type saves building the set.
		methods := slices.SortedFunc(named.Methods(), func(a, b *types.Func) int { return strings.Compare(a.Id(), b.Id()) })
		names := make([]string, len(methods))
		for i, m := range methods {
			names[i] = m.Name()
		}
		return names
	}
	if _, ok := t.Underlying().(*types.Pointer); !ok && !types.IsInterface(t) {
		t = types.NewPointer(t)
	}
	var names []string
	for method := range types.NewMethodSet(t).Methods() {
		names = append(names, method.Obj().Name())
	}
	return names
}

// declaresAllItsMethods returns the defined type t is or points to, if its
// method set is what that type declares: nothing is promoted into it.
func declaresAllItsMethods(t types.Type) (*types.Named, bool) {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil, false
	}
	switch u := named.Underlying().(type) {
	case *types.Interface, *types.Pointer:
		return nil, false
	case *types.Struct:
		for f := range u.Fields() {
			if f.Embedded() {
				return nil, false
			}
		}
	}
	return named, true
}

// literalField describes the struct literal whose field names apply at the
// cursor.
type literalField struct {
	st      *types.Struct
	set     map[string]bool
	keyOnly bool // only a field name can go here
}

// structLiteral returns the struct literal the cursor names a field of, if
// it does.
func (c *completer) structLiteral() (literalField, bool) {
	lit, editing, at, ok := c.literalAtCursor()
	if !ok {
		return literalField{}, false
	}
	t := c.literalType(lit, at)
	if t == nil {
		return literalField{}, false
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return literalField{}, false
	}
	out := literalField{st: st, set: map[string]bool{}, keyOnly: editing != nil}
	positional := 0
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			if elt != ast.Expr(c.view.ident) {
				positional++
			}
			continue
		}
		out.keyOnly = true
		if key, ok := kv.Key.(*ast.Ident); ok && kv != editing {
			out.set[key.Name] = true
		}
	}
	if !out.keyOnly && positional > 0 {
		return literalField{}, false
	}
	return out, true
}

// literalAtCursor returns the composite literal the cursor is an element or
// a key of, the key-value pair being typed if any, and the literal's index
// in the view's path.
func (c *completer) literalAtCursor() (lit *ast.CompositeLit, editing *ast.KeyValueExpr, at int, ok bool) {
	p := c.view.path
	if len(p) < 3 || c.view.ident == nil || c.exp.wantType {
		return nil, nil, 0, false
	}
	at = 1
	if kv, isKV := p[1].(*ast.KeyValueExpr); isKV {
		if kv.Key != ast.Expr(c.view.ident) {
			return nil, nil, 0, false
		}
		editing, at = kv, 2
	}
	lit, ok = p[at].(*ast.CompositeLit)
	if !ok || (lit.Type != nil && c.view.containsCursor(lit.Type)) {
		return nil, nil, 0, false
	}
	return lit, editing, at, true
}

// collectFields adds the fields of a struct literal not yet set, in
// declaration order.
func (c *completer) collectFields(lit literalField) {
	i := 0
	for f := range lit.st.Fields() {
		i++
		if lit.set[f.Name()] || (!f.Exported() && f.Pkg() != c.pkg) {
			continue
		}
		match := c.match(f.Name())
		if match == 0 {
			continue
		}
		cand := candidate{
			obj: f, label: f.Name(), kind: KindField,
			score:   (highScore*typedFactor*2 - float64(i)*1e-3) * match,
			ordered: true,
		}
		if c.isDeprecated(f) {
			cand.deprecated = true
			cand.score *= deprecatedFactor
		}
		c.candidates = append(c.candidates, cand)
	}
}

// collectLabels adds the labels the branch statement stmt may name.
func (c *completer) collectLabels(stmt *ast.BranchStmt) {
	var labels []*ast.LabeledStmt
	switch stmt.Tok {
	case token.BREAK, token.CONTINUE:
		labels = c.enclosingLabels(stmt.Tok)
	case token.GOTO:
		labels = c.gotoLabels()
	}
	score := highScore
	for _, label := range labels {
		name := label.Label.Name
		if match := c.match(name); match > 0 {
			c.candidates = append(c.candidates, candidate{label: name, kind: KindConst, score: score * match, detail: labelDetail})
			score *= depthFactor
		}
	}
}

// enclosingLabels returns the labels of the statements around the cursor
// that tok, "break" or "continue", may name, innermost first.
func (c *completer) enclosingLabels(tok token.Token) []*ast.LabeledStmt {
	var out []*ast.LabeledStmt
	for _, n := range c.view.path {
		if _, ok := n.(*ast.FuncLit); ok {
			break // labels do not cross function boundaries
		}
		s, ok := n.(*ast.LabeledStmt)
		if !ok {
			continue
		}
		switch s.Stmt.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			out = append(out, s)
		case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			if tok == token.BREAK {
				out = append(out, s)
			}
		}
	}
	return out
}

// gotoLabels returns the labels of the enclosing function that a goto at the
// cursor may jump to: those not inside a block the cursor is outside of.
func (c *completer) gotoLabels() []*ast.LabeledStmt {
	body := c.enclosingBody()
	if body == nil {
		return nil
	}
	var out []*ast.LabeledStmt
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			return c.view.containsCursor(s)
		case *ast.LabeledStmt:
			out = append(out, s)
		}
		return true
	})
	return out
}

// enclosingBody returns the body of the innermost function around the
// cursor.
func (c *completer) enclosingBody() *ast.BlockStmt {
	for _, n := range c.view.path {
		switch f := n.(type) {
		case *ast.FuncLit:
			return f.Body
		case *ast.FuncDecl:
			return f.Body
		}
	}
	return nil
}

// finish ranks the collected candidates and cuts them to the item limit.
func (c *completer) finish() []candidate {
	c.weighUsage()
	c.capQualified()
	slices.SortStableFunc(c.candidates, func(a, b candidate) int {
		if n := cmp.Compare(b.score, a.score); n != 0 {
			return n
		}
		if n := strings.Compare(a.label, b.label); n != 0 {
			return n
		}
		return strings.Compare(a.insert, b.insert)
	})
	limit := c.opts.MaxItems
	if limit <= 0 {
		limit = defaultMaxItems
	}
	if len(c.candidates) > limit {
		c.candidates = c.candidates[:limit]
		c.incomplete = true
	}
	return c.candidates
}
