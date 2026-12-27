package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"sync"
	"weak"
)

// Among candidates that fit equally well, what the code already names most is
// what is most likely wanted next. All of these together stay small beside
// what the expected type and the typed text decide.
const (
	// usageStep is what each reference adds, up to usageCap of them.
	usageStep = 0.002
	usageCap  = 50
	// sameBaseWeight counts a member used through the name at the cursor,
	// which tells its type's members apart from others named alike.
	sameBaseWeight = 10
	// unusedBonus favors a local not used yet, which is likely why it was
	// declared, and nearBonus the one declared nearer the cursor.
	unusedBonus = 0.004
	nearBonus   = 0.004
	// rootMargin is how far below a name what is reached through it stays.
	rootMargin = 0.001
)

// usageUnits is how many packages a UsageCache keeps the counts of: as many as
// are moved between while working on one change.
const usageUnits = 16

// nameCounts is how often files refer to each name, declarations aside. It
// goes by spelling alone, so that it needs no type information of the files.
type nameCounts struct {
	plain     map[string]int    // on its own
	selected  map[string]int    // after a dot, or as a key of a literal
	qualified map[[2]string]int // as "x.name", by x and name
	typeBases map[string]int    // as the x of a type written "x.name"
}

func newNameCounts() *nameCounts {
	return &nameCounts{
		plain: map[string]int{}, selected: map[string]int{},
		qualified: map[[2]string]int{}, typeBases: map[string]int{},
	}
}

func (n *nameCounts) add(m *nameCounts) {
	for name, k := range m.plain {
		n.plain[name] += k
	}
	for name, k := range m.selected {
		n.selected[name] += k
	}
	for name, k := range m.qualified {
		n.qualified[name] += k
	}
	for name, k := range m.typeBases {
		n.typeBases[name] += k
	}
}

// countNames returns what f refers to.
func countNames(f *ast.File) *nameCounts {
	n := newNameCounts()
	n.walk(f)
	return n
}

func (n *nameCounts) walk(node ast.Node) { ast.Inspect(node, n.visit) }

func (n *nameCounts) walkAll(exprs []ast.Expr) {
	for _, e := range exprs {
		n.walk(e)
	}
}

// visit counts what node refers to, leaving out the names it declares. It
// reports whether what node holds is still to be visited.
func (n *nameCounts) visit(node ast.Node) bool {
	switch x := node.(type) {
	case *ast.ImportSpec:
	case *ast.FuncDecl:
		n.funcDecl(x)
	case *ast.Field:
		n.typeExpr(x.Type)
	case *ast.ValueSpec:
		n.typeExpr(x.Type)
		n.walkAll(x.Values)
	case *ast.TypeSpec:
		n.typeExpr(x.Type)
	case *ast.CompositeLit:
		n.typeExpr(x.Type)
		n.walkAll(x.Elts)
	case *ast.TypeAssertExpr:
		n.walk(x.X)
		n.typeExpr(x.Type)
	case *ast.AssignStmt:
		if x.Tok != token.DEFINE {
			return true
		}
		n.walkAll(x.Rhs)
	case *ast.SelectorExpr:
		n.selector(x)
	case *ast.KeyValueExpr:
		if id, ok := x.Key.(*ast.Ident); ok {
			n.selected[id.Name]++
		}
		return true
	case *ast.Ident:
		n.plain[x.Name]++
		return true
	default:
		return true
	}
	return false
}

func (n *nameCounts) funcDecl(d *ast.FuncDecl) {
	if d.Recv != nil {
		n.walk(d.Recv)
	}
	n.walk(d.Type)
	if d.Body != nil {
		n.walk(d.Body)
	}
}

// typeExpr counts what the type t refers to; t is nil where none is written.
func (n *nameCounts) typeExpr(t ast.Expr) {
	if t == nil {
		return
	}
	ast.Inspect(t, func(node ast.Node) bool {
		if sel, ok := node.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				n.typeBases[id.Name]++
			}
		}
		return true
	})
	n.walk(t)
}

func (n *nameCounts) selector(sel *ast.SelectorExpr) {
	n.selected[sel.Sel.Name]++
	if id, ok := sel.X.(*ast.Ident); ok {
		n.qualified[[2]string{id.Name, sel.Sel.Name}]++
	}
	n.walk(sel.X)
}

// UsageCache keeps what completion counted in the files of a package, so that
// a file is walked once however many requests see it. The zero value is ready
// to use, and safe for concurrent use.
type UsageCache struct {
	mu    sync.Mutex
	units []*usageUnit // the last used first
}

type usageUnit struct {
	pkg string
	// current is the file last completed in and own its counts. The others
	// stay as they are from one keystroke to the next: perFile holds their
	// counts and total the sum of those. The files are held weakly, for the
	// checker to decide how long their syntax trees live.
	current weak.Pointer[ast.File]
	own     *nameCounts
	others  []weak.Pointer[ast.File]
	perFile map[weak.Pointer[ast.File]]*nameCounts
	total   *nameCounts
}

// unit returns what is kept for the package pkg, dropping the package used
// longest ago to make room.
func (u *UsageCache) unit(pkg string) *usageUnit {
	var unit *usageUnit
	if i := slices.IndexFunc(u.units, func(n *usageUnit) bool { return n.pkg == pkg }); i >= 0 {
		unit = u.units[i]
		u.units = slices.Delete(u.units, i, i+1)
	} else {
		unit = &usageUnit{pkg: pkg}
	}
	u.units = slices.Insert(u.units, 0, unit)
	if len(u.units) > usageUnits {
		u.units = slices.Delete(u.units, usageUnits, len(u.units))
	}
	return unit
}

// counts returns what the files of the package pkg other than current refer
// to, and what current does. A nil UsageCache keeps nothing.
func (u *UsageCache) counts(pkg string, current *ast.File, files []*ast.File) (others, own *nameCounts) {
	if u == nil {
		u = &UsageCache{}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	unit := u.unit(pkg)
	kept := unit.perFile
	count := func(f *ast.File, w weak.Pointer[ast.File]) *nameCounts {
		if w == unit.current {
			return unit.own
		}
		if n, ok := kept[w]; ok {
			return n
		}
		return countNames(f)
	}
	cur := weak.Make(current)
	own = count(current, cur)
	rest := make([]*ast.File, 0, len(files))
	weakRest := make([]weak.Pointer[ast.File], 0, len(files))
	for _, f := range files {
		if f != current {
			rest, weakRest = append(rest, f), append(weakRest, weak.Make(f))
		}
	}
	if unit.total == nil || !slices.Equal(unit.others, weakRest) {
		perFile := make(map[weak.Pointer[ast.File]]*nameCounts, len(rest))
		total := newNameCounts()
		for i, f := range rest {
			perFile[weakRest[i]] = count(f, weakRest[i])
			total.add(perFile[weakRest[i]])
		}
		unit.others, unit.perFile, unit.total = weakRest, perFile, total
	}
	unit.current, unit.own = cur, own
	return unit.total, own
}

// weighUsage ranks, among candidates that fit equally well, what the package
// names more often first, and among locals one not used yet.
func (c *completer) weighUsage() {
	if len(c.candidates) == 0 {
		return
	}
	others, own := c.opts.Usage.counts(c.pkg.Path(), c.file, c.cp.Files())
	base := c.selectorBase()
	var uses map[types.Object]int // of locals, counted on first use
	for i := range c.candidates {
		cand := &c.candidates[i]
		// What the language declares is left as it is.
		if cand.obj == nil || cand.obj.Pkg() == nil || cand.ordered {
			continue
		}
		var n int
		switch obj := cand.obj.(type) {
		case *types.PkgName:
			// A file's imports are its own.
			n = own.plain[obj.Name()]
			// Where any type will do, a package the file names types with
			// is as likely as a type.
			if c.exp.wantType && !c.exp.constrainsTypes() && own.typeBases[obj.Name()] > 0 {
				cand.score *= typedFactor
			}
		case *types.Var:
			if c.isLocal(obj) {
				if uses == nil {
					uses = c.localUses()
				}
				cand.score *= c.localBonus(obj, uses[obj])
				continue
			}
			n = c.references(others, cand, base) + c.references(own, cand, base)
		default:
			n = c.references(others, cand, base) + c.references(own, cand, base)
		}
		cand.score *= 1 + usageStep*float64(min(n, usageCap))
	}
}

// references returns how often n names cand's object, weighting the uses
// through base, the name the cursor's selector starts from.
func (c *completer) references(n *nameCounts, cand *candidate, base string) int {
	name := cand.obj.Name()
	if isMember(cand.obj) {
		k := n.selected[name]
		if cand.member && base != "" {
			k += sameBaseWeight * n.qualified[[2]string{base, name}]
		}
		return k
	}
	if pkg := cand.obj.Pkg(); pkg != c.pkg {
		// A dot import is named without its package.
		if q := c.qualifier(pkg); q != "" {
			return n.qualified[[2]string{q, name}]
		}
	}
	return n.plain[name]
}

// isMember reports whether obj is a field or a method.
func isMember(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Var:
		return o.IsField()
	case *types.Func:
		return o.Signature().Recv() != nil
	}
	return false
}

// selectorBase returns the name before the dot the cursor follows, if it is a
// single name.
func (c *completer) selectorBase() string {
	if c.view == nil || len(c.view.path) < 2 {
		return ""
	}
	if sel, ok := c.view.path[1].(*ast.SelectorExpr); ok {
		if id, ok := sel.X.(*ast.Ident); ok {
			return id.Name
		}
	}
	return ""
}

func (c *completer) isLocal(v *types.Var) bool {
	return !v.IsField() && v.Parent() != nil && v.Parent() != c.pkg.Scope()
}

// localUses counts the references in the declaration around the cursor, which
// holds every one of its locals.
func (c *completer) localUses() map[types.Object]int {
	uses := map[types.Object]int{}
	for _, decl := range c.file.Decls {
		if c.pos < decl.Pos() || c.pos > decl.End() {
			continue
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if obj := c.info.Uses[id]; obj != nil {
					uses[obj]++
				}
			}
			return true
		})
	}
	return uses
}

// localBonus favors an unused local, and of two the one declared nearer the
// cursor.
func (c *completer) localBonus(v *types.Var, uses int) float64 {
	bonus := 1.0
	if uses == 0 {
		bonus += unusedBonus
	}
	if dist := c.pos - v.Pos(); v.Pos().IsValid() && dist > 0 {
		bonus *= 1 + nearBonus/(1+float64(dist)/1000)
	}
	return bonus
}

// qualifierOf returns the name label reaches its candidate through, as "time"
// of "time.Second", or "".
func qualifierOf(label string) string {
	q, _, ok := strings.Cut(strings.TrimLeft(label, "&*<-[]"), ".")
	if !ok {
		return ""
	}
	return strings.TrimSuffix(q, "()")
}

// capQualified keeps what is written through a name below that name while the
// typed text starts it: it is then the name being written, and what it leads
// to comes after it.
func (c *completer) capQualified() {
	if c.prefix == "" {
		return
	}
	var capped []int
	roots := map[string]float64{}
	for i := range c.candidates {
		if q := qualifierOf(c.candidates[i].label); q != "" && hasPrefixFold(q, c.prefix) {
			capped = append(capped, i)
			roots[q] = 0
		}
	}
	if capped == nil {
		return
	}
	for i := range c.candidates {
		cand := &c.candidates[i]
		if score, ok := roots[cand.label]; ok {
			roots[cand.label] = max(score, cand.score)
		}
	}
	for _, i := range capped {
		cand := &c.candidates[i]
		// Just below the name, still in their order among themselves.
		if root := roots[qualifierOf(cand.label)]; root > 0 && cand.score >= root {
			cand.score = root * (1 - rootMargin*root/cand.score)
		}
	}
}
