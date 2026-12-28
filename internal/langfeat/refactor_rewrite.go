package langfeat

import (
	"context"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/tools/go/ast/astutil"
)

// changeQuote offers to switch the string literal at the cursor between its
// raw and interpreted forms.
func (c *actionContext) changeQuote() {
	lit, _ := enclosing[*ast.BasicLit](c.path)
	if lit == nil || lit.Kind != token.STRING {
		return
	}
	if _, isImport := c.parentOf(lit).(*ast.ImportSpec); isImport {
		return
	}
	value, err := strconv.Unquote(lit.Value)
	if err != nil {
		return
	}
	var title, text string
	if lit.Value[0] == '"' {
		if strings.ContainsRune(value, '\r') || !strconv.CanBackquote(strings.ReplaceAll(value, "\n", "")) {
			return
		}
		title, text = "Convert to raw string literal", "`"+value+"`"
	} else {
		title, text = "Convert to interpreted string literal", strconv.Quote(value)
	}
	c.add(KindChangeQuote, title, func(context.Context) ([]FileChange, error) {
		return c.change(c.edit(lit.Pos(), lit.End(), text))
	})
}

// invertIf offers to negate the condition of the enclosing if statement and
// swap its branches.
func (c *actionContext) invertIf() {
	stmt, at := enclosing[*ast.IfStmt](c.path)
	if stmt == nil {
		return
	}
	alternative, ok := stmt.Else.(*ast.BlockStmt)
	if !ok {
		return
	}
	c.add(KindInvertIf, "Invert 'if' condition", func(context.Context) ([]FileChange, error) {
		cond := c.edit(stmt.Cond.Pos(), stmt.Cond.End(), c.negate(stmt.Cond))
		if c.canUnindent(stmt, alternative, c.path[at+1:]) {
			indent := c.lineIndent(stmt.Pos())
			body := strings.TrimSpace(c.reindent(stmt.Body.Lbrace+1, stmt.Body.Rbrace, "", nil))
			lines := strings.Split(body, "\n")
			for i := range lines {
				if i > 0 && lines[i] != "" {
					lines[i] = indent + strings.TrimPrefix(lines[i], "\t")
				}
			}
			after := ""
			if body != "" {
				after = "\n\n" + indent + strings.Join(lines, "\n")
			}
			return c.change(
				cond,
				c.edit(stmt.Body.Pos(), stmt.Body.End(), c.src(alternative)),
				c.edit(stmt.Body.End(), stmt.End(), after),
			)
		}
		return c.change(
			cond,
			c.edit(stmt.Body.Pos(), stmt.Body.End(), c.src(alternative)),
			c.edit(alternative.Pos(), alternative.End(), c.src(stmt.Body)),
		)
	})
}

// canUnindent reports whether the branch ending in a return can become the
// whole if statement, its other branch following it in the enclosing list.
func (c *actionContext) canUnindent(stmt *ast.IfStmt, alternative *ast.BlockStmt, parents []ast.Node) bool {
	if stmt.Init != nil || len(alternative.List) == 0 || len(parents) == 0 {
		return false
	}
	if _, ok := alternative.List[len(alternative.List)-1].(*ast.ReturnStmt); !ok {
		return false
	}
	switch parents[0].(type) {
	case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
	default:
		return false
	}
	// Declarations must stay inside their block.
	return !slices.ContainsFunc(stmt.Body.List, declares)
}

// declares reports whether s declares a name in the block holding it.
func declares(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.DeclStmt:
		return true
	case *ast.AssignStmt:
		return s.Tok == token.DEFINE
	case *ast.LabeledStmt:
		return true
	}
	return false
}

// negate spells the logical negation of cond.
func (c *actionContext) negate(cond ast.Expr) string {
	switch e := cond.(type) {
	case *ast.Ident:
		if obj := c.info.Uses[e]; obj != nil && obj.Parent() == types.Universe {
			switch e.Name {
			case "true":
				return identFalse
			case identFalse:
				return "true"
			}
		}
		return "!" + c.src(e)
	case *ast.ParenExpr, *ast.CallExpr, *ast.StarExpr, *ast.IndexExpr, *ast.IndexListExpr, *ast.SelectorExpr:
		return "!" + c.src(e)
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			if p, ok := e.X.(*ast.ParenExpr); ok && c.tf.Line(p.X.Pos()) == c.tf.Line(p.X.End()) {
				return c.src(p.X)
			}
			return c.src(e.X)
		}
	case *ast.BinaryExpr:
		if s, ok := c.negateBinary(e); ok {
			return s
		}
	}
	return "!(" + c.src(cond) + ")"
}

// negateBinary negates e by changing its operator, where that is exact.
func (c *actionContext) negateBinary(e *ast.BinaryExpr) (string, bool) {
	between := c.slice(e.X.End(), e.Y.Pos())
	swap := func(x string, op token.Token, y string) (string, bool) {
		return x + strings.Replace(between, e.Op.String(), op.String(), 1) + y, true
	}
	switch e.Op {
	case token.LAND:
		return swap(c.disjunct(e.X), token.LOR, c.disjunct(e.Y))
	case token.LOR:
		return swap(c.conjunct(e.X), token.LAND, c.conjunct(e.Y))
	case token.EQL:
		return swap(c.src(e.X), token.NEQ, c.src(e.Y))
	case token.NEQ:
		return swap(c.src(e.X), token.EQL, c.src(e.Y))
	}
	// An ordered comparison of floating point values is false for NaN either
	// way round, so only other operands can flip the operator.
	if opposite, ok := opposites[e.Op]; ok && !mayBeFloat(c.info.TypeOf(e.X)) {
		return swap(c.src(e.X), opposite, c.src(e.Y))
	}
	return "", false
}

var opposites = map[token.Token]token.Token{
	token.LSS: token.GEQ, token.GEQ: token.LSS, token.GTR: token.LEQ, token.LEQ: token.GTR,
}

func mayBeFloat(t types.Type) bool {
	if t == nil {
		return true
	}
	if b, ok := t.Underlying().(*types.Basic); ok {
		return b.Info()&(types.IsFloat|types.IsComplex) != 0
	}
	_, generic := types.Unalias(t).(*types.TypeParam)
	return generic
}

// disjunct negates e for use as an operand of "||".
func (c *actionContext) disjunct(e ast.Expr) string { return c.negate(e) }

// conjunct negates e for use as an operand of "&&", which binds tighter than
// the "||" that negating a conjunction yields.
func (c *actionContext) conjunct(e ast.Expr) string {
	s := c.negate(e)
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.LAND {
		return "(" + s + ")"
	}
	return s
}

// splitTarget is a delimited, comma-separated list at the cursor.
type splitTarget struct {
	what             string
	items            []ast.Node
	opening, closing token.Pos
	// lastEnd is the end of the last item, including a "...".
	lastEnd token.Pos
}

// listAt returns the innermost parameter, result, argument or element list
// holding the selection.
func (c *actionContext) listAt() (splitTarget, bool) {
	var t splitTarget
	for i := range c.path {
		found, ok := listOf(c.path[i:])
		if ok && found.opening.IsValid() && found.closing.IsValid() && found.opening < c.start && c.end <= found.closing {
			t = found
			break
		}
	}
	if len(t.items) < 2 {
		return t, false
	}
	if !t.lastEnd.IsValid() {
		t.lastEnd = t.items[len(t.items)-1].End()
	}
	// A line comment would swallow what gets joined after it, and moving
	// any other comment is not worth guessing at.
	commented := slices.ContainsFunc(c.file.Comments, func(cg *ast.CommentGroup) bool {
		return cg.Pos() > t.opening && cg.End() <= t.closing
	})
	return t, !commented
}

// listOf returns the list path[0] is, if it is one.
func listOf(path []ast.Node) (splitTarget, bool) {
	switch n := path[0].(type) {
	case *ast.FieldList:
		return signatureList(n, path[1:])
	case *ast.CallExpr:
		t := splitTarget{what: "arguments", items: nodes(n.Args), opening: n.Lparen, closing: n.Rparen}
		if n.Ellipsis.IsValid() && len(n.Args) > 0 {
			t.lastEnd = n.Ellipsis + token.Pos(len("..."))
		}
		return t, true
	case *ast.CompositeLit:
		return splitTarget{what: "elements", items: nodes(n.Elts), opening: n.Lbrace, closing: n.Rbrace}, true
	}
	return splitTarget{}, false
}

// signatureList returns list if it is the parameters or results of the
// function around it.
func signatureList(list *ast.FieldList, parents []ast.Node) (splitTarget, bool) {
	if len(parents) == 0 {
		return splitTarget{}, false
	}
	var ft *ast.FuncType
	switch p := parents[0].(type) {
	case *ast.FuncType:
		ft = p
	case *ast.FuncDecl:
		ft = p.Type
	default:
		return splitTarget{}, false
	}
	t := splitTarget{what: "parameters", items: nodes(list.List), opening: list.Opening, closing: list.Closing}
	if list == ft.Results {
		t.what = "results"
	}
	return t, list == ft.Params || list == ft.Results
}

func nodes[T ast.Node](list []T) []ast.Node {
	out := make([]ast.Node, len(list))
	for i, n := range list {
		out[i] = n
	}
	return out
}

// splitJoinLines offers to put the items of the list at the cursor on their
// own lines, or all on one.
func (c *actionContext) splitJoinLines() {
	t, ok := c.listAt()
	if !ok {
		return
	}
	shared, spread := false, false
	for i := 1; i < len(t.items); i++ {
		if c.tf.Line(t.items[i-1].End()) == c.tf.Line(t.items[i].Pos()) {
			shared = true
		} else {
			spread = true
		}
	}
	rewrite := func(prefix, separator, suffix string) func(context.Context) ([]FileChange, error) {
		return func(context.Context) ([]FileChange, error) {
			edits := []Edit{
				c.edit(t.opening+1, t.items[0].Pos(), prefix),
				c.edit(t.lastEnd, t.closing, suffix),
			}
			for i := 1; i < len(t.items); i++ {
				edits = append(edits, c.edit(t.items[i-1].End(), t.items[i].Pos(), separator))
			}
			return c.change(edits...)
		}
	}
	if shared {
		indent := c.lineIndent(t.opening)
		c.add(KindSplitLines, "Split "+t.what+" into separate lines", rewrite("\n"+indent+"\t", ",\n"+indent+"\t", ",\n"+indent))
	}
	if spread {
		c.add(KindJoinLines, "Join "+t.what+" into one line", rewrite("", ", ", ""))
	}
}

// eliminateDotImport offers to qualify everything a dot import brought into
// scope.
func (c *actionContext) eliminateDotImport() {
	spec, _ := enclosing[*ast.ImportSpec](c.path)
	if spec == nil || spec.Name == nil || spec.Name.Name != "." {
		return
	}
	pkgName := c.info.PkgNameOf(spec)
	if pkgName == nil {
		return
	}
	imported := pkgName.Imported()
	name := imported.Name()
	// The new name must be free throughout the file.
	if c.pkg.Scope().Lookup(name) != nil || c.info.Scopes[c.file] != nil && c.info.Scopes[c.file].Lookup(name) != nil {
		return
	}
	uses, ok := c.dotImportUses(imported)
	if !ok {
		return
	}
	c.add(KindEliminateDotImport, "Eliminate dot import", func(context.Context) ([]FileChange, error) {
		edits := []Edit{c.edit(spec.Name.Pos(), spec.Path.Pos(), "")}
		if name != goimportsName(imported.Path()) {
			edits[0].NewText = name + " "
		}
		for _, id := range uses {
			edits = append(edits, c.edit(id.Pos(), id.Pos(), name+"."))
		}
		return c.change(edits...)
	})
}

// dotImportUses returns the identifiers that name members of imported without
// qualification; ok is false if its name is shadowed at one of them.
func (c *actionContext) dotImportUses(imported *types.Package) (uses []*ast.Ident, ok bool) {
	ok = true
	astutil.Apply(c.file, func(cur *astutil.Cursor) bool {
		id, isIdent := cur.Node().(*ast.Ident)
		if !isIdent {
			return true
		}
		obj := c.info.Uses[id]
		if obj == nil || obj.Pkg() != imported || obj.Parent() != imported.Scope() {
			return true
		}
		if sel, isSel := cur.Parent().(*ast.SelectorExpr); isSel && sel.Sel == id {
			return true
		}
		ok = ok && c.lookup(imported.Name(), id.Pos()) == nil
		uses = append(uses, id)
		return true
	}, nil)
	return uses, ok
}

// taggedStructs returns the outermost structs a tag action concerns and the
// span whose fields, at any depth, it applies to: the whole struct for a
// cursor on its "struct" keyword or on one of its fields, otherwise the
// selection. at is the field a cursor is on, or nil.
func (c *actionContext) taggedStructs() (structs []*ast.StructType, from, to token.Pos, at *ast.Field) {
	if st, depth := enclosing[*ast.StructType](c.path); st != nil {
		structs = []*ast.StructType{st}
		if depth == 0 {
			return structs, st.Pos(), st.End(), nil
		}
		if c.start != c.end {
			return structs, c.start, c.end, nil
		}
		i := slices.IndexFunc(st.Fields.List, func(f *ast.Field) bool { return c.start <= f.End() && c.end >= f.Pos() })
		if i < 0 {
			return nil, 0, 0, nil
		}
		return structs, st.Pos(), st.End(), st.Fields.List[i]
	}
	if c.start != c.end && len(c.path) > 0 {
		ast.Inspect(c.path[0], func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if ok {
				structs = append(structs, st)
			}
			return !ok
		})
	}
	return structs, c.start, c.end, nil
}

// modifyTags offers to add JSON tags to the selected struct fields, or to
// remove their tags.
func (c *actionContext) modifyTags() {
	structs, from, to, at := c.taggedStructs()
	add, remove := c.tagEdits(structs, from, to)
	if len(add) > 0 {
		c.add(KindAddTags, "Add struct tags", func(context.Context) ([]FileChange, error) { return c.changeStructs(structs, add) })
	}
	// A cursor on a field without a tag does not ask to remove the others'.
	if len(remove) > 0 && (at == nil || at.Tag != nil) {
		c.add(KindRemoveTags, "Remove struct tags", func(context.Context) ([]FileChange, error) { return c.changeStructs(structs, remove) })
	}
}

// tagEdits returns the edits that add JSON tags to the fields of structs
// overlapping [from, to], those of nested structs included, and the edits that
// remove their tags. Tags go on the exported fields, or, if none of an
// outermost struct's selected ones is, as in a table test's case type, on all
// of them.
func (c *actionContext) tagEdits(structs []*ast.StructType, from, to token.Pos) (add, remove []Edit) {
	selected := func(f *ast.Field) bool { return from <= f.End() && to >= f.Pos() }
	exported := func(f *ast.Field) bool { return len(f.Names) == 1 && f.Names[0].IsExported() }
	for _, root := range structs {
		all := !slices.ContainsFunc(root.Fields.List, func(f *ast.Field) bool { return selected(f) && exported(f) })
		ast.Inspect(root, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok {
				return true
			}
			for _, f := range st.Fields.List {
				if !selected(f) {
					continue
				}
				if f.Tag != nil {
					remove = append(remove, c.edit(f.Type.End(), f.Tag.End(), ""))
				}
				if e, ok := c.jsonTagEdit(f); ok && (all || exported(f)) {
					add = append(add, e)
				}
			}
			return true
		})
	}
	return add, remove
}

// jsonTagEdit returns the edit that gives f a JSON tag named after it. ok is
// false unless f declares one name and its tag, if any, can take the key.
func (c *actionContext) jsonTagEdit(f *ast.Field) (_ Edit, ok bool) {
	if len(f.Names) != 1 {
		return Edit{}, false
	}
	key := `json:"` + snakeCase(f.Names[0].Name) + `"`
	if f.Tag == nil {
		return c.edit(f.Type.End(), f.Type.End(), " `"+key+"`"), true
	}
	value, err := strconv.Unquote(f.Tag.Value)
	if err != nil || strings.Contains(value, "json:") || strings.ContainsRune(value+key, '`') {
		return Edit{}, false
	}
	return c.edit(f.Tag.Pos(), f.Tag.End(), "`"+strings.TrimSpace(value+" "+key)+"`"), true
}

// changeStructs is change for edits inside structs, which it leaves as gofmt
// writes them even in a file that is otherwise not formatted.
func (c *actionContext) changeStructs(structs []*ast.StructType, edits []Edit) ([]FileChange, error) {
	var whole []Edit
	for _, st := range structs {
		start, end := c.off(st.Pos()), c.off(st.End())
		var inside []Edit
		for _, e := range edits {
			if e.Range.StartOffset >= start && e.Range.EndOffset <= end {
				e.Range.StartOffset -= start
				e.Range.EndOffset -= start
				inside = append(inside, e)
			}
		}
		if len(inside) == 0 {
			continue
		}
		text, err := splice(c.text[start:end], inside)
		if err != nil {
			return nil, err
		}
		// A struct type alone is no source file; behind "type _" it is, and
		// format.Source keeps the indentation in front of it.
		head := indentAt(c.text, start) + "type _ "
		if formatted, err := format.Source(append([]byte(head), text...)); err == nil {
			text = formatted[len(head):]
		}
		whole = append(whole, Edit{Range: Range{StartOffset: start, EndOffset: end}, NewText: string(text)})
	}
	return c.change(whole...)
}

// snakeCase converts a Go identifier to snake_case, keeping runs of capitals
// such as initialisms together.
func snakeCase(name string) string {
	runes := []rune(name)
	var b strings.Builder
	for i, r := range runes {
		boundary := i > 0 && unicode.IsUpper(r) && (!unicode.IsUpper(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1]))
		if boundary && runes[i-1] != '_' {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
