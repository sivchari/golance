package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"sort"

	"github.com/sivchari/golance/internal/check"
	"golang.org/x/tools/go/ast/astutil"
)

// HighlightKind categorizes a Highlight, independent of any LSP protocol
// type.
type HighlightKind int

// Kinds a Highlight can have.
const (
	HighlightRead HighlightKind = iota
	HighlightWrite
	// HighlightText marks an occurrence that is neither a read nor a write
	// of a variable: a keyword, a type, a function or package name.
	HighlightText
)

// Highlight is one occurrence, within a single file, of the symbol a
// DocumentHighlight query resolved.
type Highlight struct {
	Range Range
	Kind  HighlightKind
}

// DocumentHighlight returns everything, within file, related to the syntax
// at offset (a byte offset from the start of file), sorted by position.
//
// That is every occurrence of the identifier at offset, the operand and
// argument pairs of a printf-style call, the result parameters and return
// operands sharing a position, and the statements belonging to the same
// loop, switch, select or function as a control-flow keyword. It returns
// (nil, nil) if nothing at offset has anything to highlight.
func DocumentHighlight(cp *check.CheckedPackage, file string, offset int, opts ...HighlightOption) ([]Highlight, error) {
	astFile, pos, tf, err := locate(cp, file, offset)
	if err != nil {
		return nil, err
	}
	h := &highlighter{
		info:     cp.Info(),
		declared: cp.Declared,
		pkg:      cp.Package(),
		file:     astFile,
		tf:       tf,
		seen:     make(map[Range]HighlightKind),
	}
	for _, opt := range opts {
		opt(h)
	}
	h.run(highlightPath(astFile, pos), pos)
	if len(h.seen) == 0 {
		return nil, nil
	}

	out := make([]Highlight, 0, len(h.seen))
	for r, k := range h.seen {
		out = append(out, Highlight{Range: r, Kind: k})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Range, out[j].Range
		if a.StartOffset != b.StartOffset {
			return a.StartOffset < b.StartOffset
		}
		return a.EndOffset < b.EndOffset
	})
	return out, nil
}

// highlightPath returns the nodes enclosing pos, innermost first. An
// identifier ending exactly at pos wins over its parent, so a cursor placed
// right after a name still selects it.
func highlightPath(file *ast.File, pos token.Pos) []ast.Node {
	path, _ := astutil.PathEnclosingInterval(file, pos, pos)
	if len(path) > 0 {
		switch path[0].(type) {
		case *ast.Ident, *ast.BasicLit, *ast.BranchStmt:
			return path
		}
	}
	if pos > file.FileStart {
		prev, _ := astutil.PathEnclosingInterval(file, pos-1, pos-1)
		if len(prev) > 0 {
			if id, ok := prev[0].(*ast.Ident); ok && id.End() == pos {
				return prev
			}
		}
	}
	return path
}

// highlighter collects the ranges one DocumentHighlight query reports.
type highlighter struct {
	info *types.Info
	// declared is CheckedPackage.Declared of the package info describes.
	declared func(obj types.Object) types.Object
	pkg      *types.Package
	file     *ast.File
	tf       *token.File
	seen     map[Range]HighlightKind
	find     func(obj types.Object) (Declaration, bool)
}

// HighlightOption configures a DocumentHighlight query.
type HighlightOption func(*highlighter)

// WithFieldDeclarations supplies the source declaring a field of another
// package, by which two objects of one field are recognized.
func WithFieldDeclarations(find func(obj types.Object) (Declaration, bool)) HighlightOption {
	return func(h *highlighter) { h.find = find }
}

// add records [start, end); the first kind recorded for a range wins.
func (h *highlighter) add(start, end token.Pos, kind HighlightKind) {
	r := rangeOf(h.tf, start, end)
	if _, ok := h.seen[r]; !ok {
		h.seen[r] = kind
	}
}

func (h *highlighter) node(n ast.Node, kind HighlightKind) { h.add(n.Pos(), n.End(), kind) }

func (h *highlighter) keyword(at token.Pos, word string) {
	h.add(at, at+token.Pos(len(word)), HighlightText)
}

func (h *highlighter) run(path []ast.Node, pos token.Pos) {
	if len(path) == 0 {
		return
	}
	for _, n := range path {
		if call, ok := n.(*ast.CallExpr); ok {
			h.printf(call, pos)
		}
	}

	switch n := path[0].(type) {
	case *ast.BasicLit:
		if len(path) > 1 {
			if spec, ok := path[1].(*ast.ImportSpec); ok {
				h.importSpec(spec)
				return
			}
		}
		h.funcFlow(path)
	case *ast.ReturnStmt, *ast.FuncDecl, *ast.FuncType:
		h.funcFlow(path)
	case *ast.Ident:
		if n == h.file.Name {
			return
		}
		// Identifiers first: an operand keeps its read/write kind.
		h.ident(n, path)
		h.funcFlow(path)
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		if stmt, ok := path[0].(ast.Stmt); ok {
			h.breakable(stmt, labelOf(path, 0))
		}
	case *ast.BranchStmt:
		h.branch(n, path)
	}
}

// labelOf returns the label of path[i], or nil.
func labelOf(path []ast.Node, i int) *ast.Ident {
	if i+1 < len(path) {
		if l, ok := path[i+1].(*ast.LabeledStmt); ok {
			return l.Label
		}
	}
	return nil
}

func (h *highlighter) importSpec(spec *ast.ImportSpec) {
	h.node(spec, HighlightText)
	pkgName := h.info.PkgNameOf(spec)
	if pkgName == nil {
		return
	}
	ast.Inspect(h.file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && h.info.Uses[id] == pkgName {
			h.node(id, HighlightText)
		}
		return true
	})
}

// ident highlights every occurrence of the object id denotes. Identifiers
// with no object (an undefined name) match other such identifiers of the
// same name.
func (h *highlighter) ident(id *ast.Ident, path []ast.Node) {
	obj := h.info.ObjectOf(id)
	if symbolic := h.typeSwitchSymbol(obj, id, path); symbolic != nil {
		h.typeSwitch(symbolic)
		return
	}
	o := &occurrences{h: h, name: id.Name, obj: h.declared(obj)}
	ast.Inspect(h.file, o.visit)
}

// occurrences highlights the identifiers of one name denoting one object.
type occurrences struct {
	h    *highlighter
	name string
	obj  types.Object
	same map[types.Object]bool // what denotes answered for other objects
}

func (o *occurrences) mark(n *ast.Ident, kind HighlightKind) {
	if n.Name == o.name && o.denotes(o.h.declared(o.h.info.ObjectOf(n))) {
		o.h.node(n, kind)
	}
}

// denotes reports whether obj is the object searched for.
func (o *occurrences) denotes(obj types.Object) bool {
	if obj == o.obj {
		return true
	}
	same, known := o.same[obj]
	if !known {
		same = o.h.sameImportedField(obj, o.obj)
		if o.same == nil {
			o.same = make(map[types.Object]bool)
		}
		o.same[obj] = same
	}
	return same
}

// sameImportedField reports whether a and b are one field of another package.
//
// The export data of a package naming a type defined from another writes that
// type's struct out again, so one field can be several objects. Their structs
// are then identical; so are those of two declarations written alike, which
// only the source tells apart.
func (h *highlighter) sameImportedField(a, b types.Object) bool {
	x, ok := a.(*types.Var)
	if !ok || h.find == nil || !x.IsField() || x.Pkg() == h.pkg {
		return false
	}
	y, ok := b.(*types.Var)
	if !ok || !y.IsField() || x.Pkg() != y.Pkg() || x.Name() != y.Name() {
		return false
	}
	ox, oy := fieldOwner(x.Origin()), fieldOwner(y.Origin())
	if ox == nil || oy == nil || !types.Identical(ox.Type().Underlying(), oy.Type().Underlying()) {
		return false
	}
	dx, okx := h.find(x.Origin())
	dy, oky := h.find(y.Origin())
	return okx && oky && dx.Fset.Position(dx.Pos) == dy.Fset.Position(dy.Pos)
}

// written marks the identifier an assignment to e stores into.
func (o *occurrences) written(e ast.Expr) {
	switch e := e.(type) {
	case *ast.Ident:
		o.mark(e, HighlightWrite)
	case *ast.SelectorExpr:
		o.mark(e.Sel, HighlightWrite)
	case *ast.StarExpr:
		o.written(e.X)
	case *ast.ParenExpr:
		o.written(e.X)
	}
}

// visit marks what n holds. Writes are found on the way down, before the
// identifiers themselves are visited, so that add's first-kind-wins rule
// keeps them.
func (o *occurrences) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.AssignStmt:
		for _, lhs := range n.Lhs {
			o.written(lhs)
		}
	case *ast.GenDecl:
		o.declaration(n)
	case *ast.IncDecStmt:
		o.written(n.X)
	case *ast.SendStmt:
		o.written(n.Chan)
	case *ast.CompositeLit:
		o.h.structKeys(n, o.written)
	case *ast.RangeStmt:
		o.written(n.Key)
		o.written(n.Value)
	case *ast.Field:
		for _, name := range n.Names {
			o.mark(name, HighlightText)
		}
	case *ast.Ident:
		if _, ok := o.h.info.ObjectOf(n).(*types.Var); ok {
			o.mark(n, HighlightRead)
		} else {
			o.mark(n, HighlightText)
		}
	case *ast.ImportSpec:
		o.importName(n)
	}
	return true
}

func (o *occurrences) declaration(decl *ast.GenDecl) {
	if decl.Tok != token.CONST && decl.Tok != token.VAR {
		return
	}
	for _, spec := range decl.Specs {
		if vs, ok := spec.(*ast.ValueSpec); ok {
			for _, name := range vs.Names {
				o.written(name)
			}
		}
	}
}

// importName marks the spec declaring the package name searched for.
func (o *occurrences) importName(spec *ast.ImportSpec) {
	if pkgName := o.h.info.PkgNameOf(spec); o.obj == nil || pkgName != o.obj {
		return
	}
	if spec.Name != nil {
		o.h.node(spec.Name, HighlightText)
		return
	}
	o.h.node(spec, HighlightText)
}

// structKeys reports the field names a struct literal assigns to written.
func (h *highlighter) structKeys(lit *ast.CompositeLit, written func(ast.Expr)) {
	t := h.info.TypeOf(lit)
	if t == nil {
		return
	}
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if _, ok := t.Underlying().(*types.Struct); !ok {
		return
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			written(kv.Key)
		}
	}
}

// typeSwitchSymbol returns the type switch whose symbolic variable id
// denotes, or nil. go/types gives that variable one implicit object per
// case clause and none at its declaration, so ordinary object matching
// cannot relate them.
func (h *highlighter) typeSwitchSymbol(obj types.Object, id *ast.Ident, path []ast.Node) *ast.TypeSwitchStmt {
	for _, n := range path {
		ts, ok := n.(*ast.TypeSwitchStmt)
		if !ok {
			continue
		}
		sym := symbolicIdent(ts)
		if sym == nil || sym.Name != id.Name {
			continue
		}
		if sym == id || obj != nil && h.isImplicitOf(ts, obj) {
			return ts
		}
	}
	return nil
}

func symbolicIdent(ts *ast.TypeSwitchStmt) *ast.Ident {
	assign, ok := ts.Assign.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 {
		return nil
	}
	id, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		return nil
	}
	return id
}

func (h *highlighter) isImplicitOf(ts *ast.TypeSwitchStmt, obj types.Object) bool {
	for _, clause := range ts.Body.List {
		if h.info.Implicits[clause] == obj {
			return true
		}
	}
	return false
}

func (h *highlighter) typeSwitch(ts *ast.TypeSwitchStmt) {
	sym := symbolicIdent(ts)
	h.node(sym, HighlightWrite)
	ast.Inspect(ts.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == sym.Name {
			if obj := h.info.Uses[id]; obj != nil && h.isImplicitOf(ts, obj) {
				h.node(id, HighlightRead)
			}
		}
		return true
	})
}

// funcFlow relates result parameters to return operands: on the func or
// return keyword every exit of the function is highlighted, and on a result
// or a return operand every result and operand in the same position.
func (h *highlighter) funcFlow(path []ast.Node) {
	funcType, body, ret, ok := enclosingFuncFlow(path)
	if !ok {
		return
	}
	cursor := path[0]
	within := func(n ast.Node) bool { return n.Pos() <= cursor.Pos() && cursor.Pos() < n.End() }

	funcEnd := funcType.Func + token.Pos(len("func"))
	all := ret != nil && cursor == ast.Node(ret) ||
		funcType.Func.IsValid() && funcType.Func <= cursor.Pos() && cursor.Pos() < funcEnd

	var indexes map[int]bool
	switch {
	case all:
		if funcType.Func.IsValid() {
			h.keyword(funcType.Func, "func")
		}
	case ret == nil && (funcType.Results == nil || !within(funcType.Results)):
		return
	default:
		indexes = operandIndexes(ret, within)
		if funcType.Results != nil {
			h.resultFields(funcType.Results, indexes, within)
		}
	}
	if body != nil {
		h.exits(body, all, indexes)
	}
}

// operandIndexes returns the set holding the position of the operand of ret
// the cursor is within, if there is one.
func operandIndexes(ret *ast.ReturnStmt, within func(ast.Node) bool) map[int]bool {
	indexes := make(map[int]bool)
	if ret == nil {
		return indexes
	}
	for i, res := range ret.Results {
		if within(res) {
			indexes[i] = true
			break
		}
	}
	return indexes
}

// exits highlights the return statements of a function body: whole with all
// set, and otherwise their operands at the given positions.
func (h *highlighter) exits(body *ast.BlockStmt, all bool, indexes map[int]bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if all {
				h.node(n, HighlightText)
				return false
			}
			for i, res := range n.Results {
				if indexes[i] {
					h.node(res, HighlightText)
				}
			}
			return false
		}
		return true
	})
}

// enclosingFuncFlow returns the function around path and the return
// statement the cursor is in, if any. ok is false when there is no function
// or the cursor is inside a call argument or a key/value pair, where
// highlighting control flow would be noise.
func enclosingFuncFlow(path []ast.Node) (funcType *ast.FuncType, body *ast.BlockStmt, ret *ast.ReturnStmt, ok bool) {
	for i, n := range path {
		switch n := n.(type) {
		case *ast.KeyValueExpr:
			return nil, nil, nil, false
		case *ast.FuncLit:
			return n.Type, n.Body, ret, true
		case *ast.FuncDecl:
			return n.Type, n.Body, ret, true
		case *ast.ReturnStmt:
			ret = n
		}
		if i+1 < len(path) {
			if call, isCall := path[i+1].(*ast.CallExpr); isCall && isArgOf(call, n) {
				return nil, nil, nil, false
			}
		}
	}
	return nil, nil, nil, false
}

func isArgOf(call *ast.CallExpr, n ast.Node) bool {
	for _, arg := range call.Args {
		if ast.Node(arg) == n {
			return true
		}
	}
	return false
}

// resultFields highlights the result parameter the cursor is in or that
// indexes already selects, and records the positions it covers in indexes.
func (h *highlighter) resultFields(results *ast.FieldList, indexes map[int]bool, within func(ast.Node) bool) {
	i := 0
	for _, field := range results.List {
		for j, name := range field.Names {
			if within(name) || indexes[i+j] {
				h.node(name, HighlightText)
				indexes[i+j] = true
				return
			}
		}
		if within(field) || indexes[i] {
			h.node(field, HighlightText)
			indexes[i] = true
			if within(field) {
				for j := range field.Names {
					indexes[i+j] = true
				}
			}
			return
		}
		i += max(len(field.Names), 1)
	}
}

// branch highlights the statement a break, continue or goto transfers
// control out of or to, along with that statement's other branches.
func (h *highlighter) branch(br *ast.BranchStmt, path []ast.Node) {
	if br.Tok == token.GOTO {
		h.gotoFlow(br, path)
		return
	}
	if stmt, label := branchTarget(h.info, br, path); stmt != nil {
		h.breakable(stmt, label)
	}
}

// branchTarget returns the statement that br, a break, continue or
// fallthrough at the start of path, leaves or resumes, and its label; a nil
// statement if nothing in the function around br can be it.
func branchTarget(info *types.Info, br *ast.BranchStmt, path []ast.Node) (ast.Stmt, *ast.Ident) {
	for i := 1; i < len(path); i++ {
		switch path[i].(type) {
		case *ast.FuncLit, *ast.FuncDecl:
			return nil, nil
		}
		stmt, ok := path[i].(ast.Stmt)
		if !ok || !isBreakable(stmt) {
			continue
		}
		label := labelOf(path, i)
		if br.Label != nil {
			if label == nil || info.Uses[br.Label] != info.Defs[label] {
				continue
			}
		} else if br.Tok == token.CONTINUE && !isLoop(stmt) {
			continue
		}
		return stmt, label
	}
	return nil, nil
}

// gotoFlow highlights a goto statement's target label and every goto naming
// it.
func (h *highlighter) gotoFlow(br *ast.BranchStmt, path []ast.Node) {
	if br.Label == nil {
		return
	}
	target := h.info.Uses[br.Label]
	if target == nil {
		return
	}
	ast.Inspect(path[len(path)-1], func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BranchStmt:
			if n.Tok == token.GOTO && n.Label != nil && h.info.Uses[n.Label] == target {
				h.node(n, HighlightText)
			}
		case *ast.LabeledStmt:
			if h.info.Defs[n.Label] == target {
				h.node(n.Label, HighlightText)
			}
		}
		return true
	})
}

func isLoop(n ast.Node) bool {
	switch n.(type) {
	case *ast.ForStmt, *ast.RangeStmt:
		return true
	}
	return false
}

// isBreakable reports whether an unlabeled break can leave n.
func isBreakable(n ast.Node) bool {
	switch n.(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		return true
	}
	return false
}

// breakable highlights stmt's keyword and the branch statements that target
// it: break (and, for a loop, continue), either unlabeled and not captured
// by a nested statement, or naming label.
func (h *highlighter) breakable(stmt ast.Stmt, label *ast.Ident) {
	switch stmt.(type) {
	case *ast.ForStmt, *ast.RangeStmt:
		h.keyword(stmt.Pos(), "for")
	case *ast.SwitchStmt, *ast.TypeSwitchStmt:
		h.keyword(stmt.Pos(), "switch")
	case *ast.SelectStmt:
		h.keyword(stmt.Pos(), "select")
	}
	var target types.Object
	if label != nil {
		target = h.info.Defs[label]
	}

	var walk func(root ast.Node, breakCaptured, continueCaptured bool)
	walk = func(root ast.Node, breakCaptured, continueCaptured bool) {
		ast.Inspect(root, func(n ast.Node) bool {
			if n != root && n != nil {
				switch {
				case isLoop(n):
					walk(n, true, true)
					return false
				case isBreakable(n):
					walk(n, true, continueCaptured)
					return false
				}
			}
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.BranchStmt:
				if h.targets(n, target, stmt, breakCaptured, continueCaptured) {
					h.node(n, HighlightText)
				}
			}
			return true
		})
	}
	walk(stmt, false, false)
}

// targets reports whether br, found inside stmt, transfers control out of
// stmt (labeled target, or nil).
func (h *highlighter) targets(br *ast.BranchStmt, target types.Object, stmt ast.Stmt, breakCaptured, continueCaptured bool) bool {
	if br.Tok != token.BREAK && (br.Tok != token.CONTINUE || !isLoop(stmt)) {
		return false
	}
	if br.Label != nil {
		return target != nil && h.info.Uses[br.Label] == target
	}
	if br.Tok == token.BREAK {
		return !breakCaptured
	}
	return !continueCaptured
}

// printf highlights the format directive and argument pair under pos in a
// call that looks like a printf wrapper: a variadic function whose last
// fixed parameter is given as a string literal.
func (h *highlighter) printf(call *ast.CallExpr, pos token.Pos) {
	if lit, first, ok := formatLiteral(h.info, call); ok {
		h.formatPairs(call, formatOperands(lit, first), pos)
	}
}

// formatPairs highlights the directives and arguments of call paired with
// the one under pos.
func (h *highlighter) formatPairs(call *ast.CallExpr, operands []formatOperand, pos token.Pos) {
	matched := make(map[int]bool)
	for _, op := range operands {
		var arg ast.Expr
		if op.arg < len(call.Args) {
			arg = call.Args[op.arg]
		}
		inOperand := op.start <= pos && pos < op.end
		inArg := arg != nil && arg.Pos() <= pos && pos <= arg.End()
		if !inOperand && !inArg {
			continue
		}
		h.add(op.start, op.end, HighlightWrite)
		if arg != nil {
			matched[op.arg] = true
			h.node(arg, HighlightRead)
		}
	}
	// An explicit argument index lets several directives consume one
	// argument; they all belong to the same group.
	for _, op := range operands {
		if matched[op.arg] {
			h.add(op.start, op.end, HighlightWrite)
		}
	}
}
