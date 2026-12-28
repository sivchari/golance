package langfeat

import (
	"bytes"
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// Base scores. A candidate fitting the expected type scores typedFactor
// times its base, so fitting outweighs every other consideration.
const (
	lowScore     = 0.01
	stdScore     = 1.0
	highScore    = 10.0
	typedFactor  = 10.0
	literalScore = highScore / 2
	caseScore    = highScore * 2
	// depthFactor ranks each enclosing scope or embedding level below the
	// one inside it.
	depthFactor = 0.99
	// embeddedFactor ranks a promoted member below the type's own.
	embeddedFactor = 0.9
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
	fit        fit
	edits      []Edit
	// insert overrides label as the inserted text.
	insert  string
	snippet bool
	filter  string
	detail  string
	// member marks a candidate reached through a selector, where an
	// operator goes before the selector's base.
	member bool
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
	match := matchScore(c.prefix, label)
	if match == 0 || obj.Name() == "_" || c.hidden(obj) {
		return nil
	}
	if _, isPackage := obj.(*types.PkgName); c.exp.qualifier && !isPackage {
		return nil
	}
	cand := candidate{obj: obj, label: label, kind: kindForObject(obj), score: base * match}
	if c.exp.wantType {
		if !c.scoreTypeName(&cand) {
			return nil
		}
	} else {
		c.scoreValue(&cand, addressable)
	}
	c.weighObject(&cand)
	c.candidates = append(c.candidates, cand)
	return &c.candidates[len(c.candidates)-1]
}

// scoreTypeName rates cand for a position naming a type, and reports whether
// it may appear there at all.
func (c *completer) scoreTypeName(cand *candidate) bool {
	switch cand.obj.(type) {
	case *types.PkgName:
		// Only on the way to a type.
		cand.score *= 0.8
		return true
	case *types.TypeName:
	default:
		return false
	}
	if !c.exp.constrainsTypes() {
		return true
	}
	op, ok := c.fitType(cand.obj.Type())
	if !ok {
		return c.exp.kinds == 0 && c.exp.assertableFrom == nil
	}
	cand.score *= typedFactor
	cand.typed = true
	cand.fit.prefix = op
	return true
}

// scoreValue rates cand for a position taking a value, deciding how it has
// to be written there.
func (c *completer) scoreValue(cand *candidate, addressable bool) {
	if _, isType := cand.obj.(*types.TypeName); isType {
		// A type name is a value only through a conversion or a literal.
		cand.score *= 0.9
		return
	}
	cand.fit = c.fitValue(cand.obj, cand.obj.Type(), addressable)
	if cand.fit.weight > 0 {
		cand.score *= typedFactor * cand.fit.weight
		cand.typed = true
	}
	if !cand.typed && isFuncObject(cand.obj) {
		cand.fit.call = true
	}
	// go and defer take a call, whatever it returns.
	if _, ok := cand.obj.Type().Underlying().(*types.Signature); ok && c.exp.call {
		cand.fit.call = true
	}
}

// weighObject applies to cand what does not depend on the expected type.
func (c *completer) weighObject(cand *candidate) {
	obj := cand.obj
	if cand.fit.call && cand.kind == KindMethod {
		cand.score *= 0.9
	}
	if !obj.Exported() && obj.Parent() != types.Universe {
		cand.score *= 1.1
	}
	cand.score *= nameAffinity(c.exp.name, obj)
	if c.exp.used[obj] {
		cand.score *= 0.1
	}
	c.penalizeDeprecated(cand)
}

// penalizeDeprecated marks and demotes a deprecated candidate.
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

// nameAffinity favors a value named like the parameter or field it fills.
func nameAffinity(want string, obj types.Object) float64 {
	if want == "" {
		return 1
	}
	switch obj.(type) {
	case *types.Var, *types.Const, *types.Func:
	default:
		return 1
	}
	name, want := strings.ToLower(obj.Name()), strings.ToLower(want)
	switch {
	case name == want:
		return 1.3
	case len(name) >= 3 && len(want) >= 3 && (strings.Contains(name, want) || strings.Contains(want, name)):
		return 1.1
	}
	return 1
}

// collectLexical adds the objects visible at the cursor.
func (c *completer) collectLexical() {
	excluded := c.declaredHere()
	inConst := c.inConstDecl()
	seen := map[string]bool{}
	score := stdScore
	for s := c.scope; s != nil; s = s.Parent() {
		if c.ctx.Err() != nil {
			return
		}
		for _, name := range s.Names() {
			if seen[name] || matchScore(c.prefix, name) == 0 {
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
			base := score
			if name == nilName && s == types.Universe {
				base /= 2
			}
			c.addObject(obj, name, base, isVariable(obj))
		}
		score *= depthFactor
	}
	c.collectTypeConstants()
	c.collectTypeLiteralNames()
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
			if obj := scope.Lookup(name); obj.Exported() {
				c.addMember(c.addObject(obj, name, stdScore, isVariable(obj)))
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
	for _, m := range c.members(t, c.addressable(sel.X)) {
		base := stdScore
		if _, ok := m.obj.(*types.Var); !ok {
			base -= 0.005
		}
		for range m.depth {
			base *= embeddedFactor
		}
		c.addMember(c.addObject(m.obj, m.obj.Name(), base, m.addressable))
	}
	c.collectPostfix(sel, t)
	c.collectDeep()
	c.collectStatements()
}

// addMember marks cand, if any, as reached through a selector.
func (c *completer) addMember(cand *candidate) {
	if cand != nil {
		cand.member = true
	}
}

// collectMethodExpr adds the methods usable as "T.method".
func (c *completer) collectMethodExpr(t types.Type) {
	ms := types.NewMethodSet(t)
	for method := range ms.Methods() {
		obj := method.Obj()
		if !obj.Exported() && obj.Pkg() != c.pkg {
			continue
		}
		match := matchScore(c.prefix, obj.Name())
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
	methodSet := t
	if _, ok := t.Underlying().(*types.Pointer); !ok && !types.IsInterface(t) {
		methodSet = types.NewPointer(t)
	}
	for method := range types.NewMethodSet(methodSet).Methods() {
		add(method.Obj().Name())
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

// literalField describes the struct literal whose field names apply at the
// cursor.
type literalField struct {
	st        *types.Struct
	set       map[string]bool
	keyOnly   bool // only a field name can go here
	multiline bool // the cursor is below the literal's opening brace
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
	if brace, ok := c.view.origOffset(c.view.tf.Offset(lit.Lbrace), false); ok {
		out.multiline = bytes.IndexByte(c.text[brace:c.identStart], '\n') >= 0
	}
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
		match := matchScore(c.prefix, f.Name())
		if match == 0 {
			continue
		}
		cand := candidate{
			obj: f, label: f.Name(), kind: KindField,
			score: (highScore*typedFactor*2 - float64(i)*1e-3) * match,
		}
		if c.isDeprecated(f) {
			cand.deprecated = true
			cand.score *= deprecatedFactor
		}
		// A key is written with its colon, unless one follows already.
		if c.opts.Snippets && c.nextByte() != ':' {
			cand.insert, cand.snippet = c.keySnippet(f, lit.multiline), true
		}
		c.candidates = append(c.candidates, cand)
	}
}

// keySnippet writes field as the key of a literal element, up to its value.
func (c *completer) keySnippet(field *types.Var, multiline bool) string {
	var value string
	if c.opts.Placeholders {
		value = escapeSnippet(types.TypeString(field.Type(), c.qualifier))
	}
	key := escapeSnippet(field.Name()) + ": ${1:" + value + "}"
	// Each element of a literal spanning lines ends with a comma.
	if multiline && c.nextByte() != ',' {
		key += ","
	}
	return key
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
		if match := matchScore(c.prefix, name); match > 0 {
			c.candidates = append(c.candidates, candidate{label: name, kind: KindConst, score: score * match, detail: "label"})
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

// weighUsage breaks ties among equally fitting candidates: what the package
// refers to often ranks higher, and so does a local that nothing uses yet,
// which is likely the reason it was declared.
func (c *completer) weighUsage() {
	uses := c.countUses()
	for i := range c.candidates {
		cand := &c.candidates[i]
		n, ok := uses[cand.obj]
		if !ok {
			continue
		}
		if v, isVar := cand.obj.(*types.Var); isVar && c.isLocal(v) {
			cand.score *= c.localBonus(v, n)
			continue
		}
		cand.score *= 1 + 0.002*float64(min(n, 50))
	}
}

// canRank reports whether the check tells how often the package refers to each
// candidate's object.
func (c *completer) canRank() bool {
	return !slices.ContainsFunc(c.candidates, func(cand candidate) bool {
		if cand.obj == nil {
			return false
		}
		_, ok := c.cp.UsesElsewhere(cand.obj)
		return !ok
	})
}

// countUses returns how often the package refers to each candidate's object.
func (c *completer) countUses() map[types.Object]int {
	uses := make(map[types.Object]int, len(c.candidates))
	for i := range c.candidates {
		if obj := c.candidates[i].obj; obj != nil && obj.Pkg() != nil {
			uses[obj] = 0
		}
	}
	if len(uses) == 0 {
		return uses
	}
	for _, obj := range c.info.Uses {
		if n, ok := uses[obj]; ok {
			uses[obj] = n + 1
		}
	}
	for obj, n := range uses {
		elsewhere, _ := c.cp.UsesElsewhere(obj)
		uses[obj] = n + elsewhere
	}
	return uses
}

func (c *completer) isLocal(v *types.Var) bool {
	return !v.IsField() && v.Parent() != nil && v.Parent() != c.pkg.Scope()
}

// localBonus favors an unused local, and of two the one declared nearer the
// cursor. Both bonuses together stay below one level of scope.
func (c *completer) localBonus(v *types.Var, uses int) float64 {
	bonus := 1.0
	if uses == 0 {
		bonus = 1.004
	}
	if dist := c.pos - v.Pos(); v.Pos().IsValid() && dist > 0 {
		bonus *= 1 + 0.004/(1+float64(dist)/1000)
	}
	return bonus
}
