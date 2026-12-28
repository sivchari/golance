package langfeat

import (
	"go/ast"
	"go/types"
	"strconv"
	"strings"
)

// selectorOf returns the selector whose Sel is the identifier at the cursor.
func selectorOf(path []ast.Node) (*ast.SelectorExpr, bool) {
	if len(path) < 2 {
		return nil, false
	}
	sel, ok := path[1].(*ast.SelectorExpr)
	if !ok || ast.Node(sel.Sel) != path[0] {
		return nil, false
	}
	return sel, true
}

// postfix is the context of one postfix completion: the receiver "x" of
// "x.name!".
type postfix struct {
	c    *completer
	x    string // source of the receiver
	t    types.Type
	stmt bool // the selector is a whole statement
	// assignable reports that x can be assigned to.
	assignable bool
	// remove deletes the receiver and the dot.
	remove Edit
}

// add offers "name!", replacing the receiver and the typed text with the
// snippet text. imports are the standard library packages text refers to.
func (p *postfix) add(name, detail, text string, imports ...string) {
	c := p.c
	match := matchScore(c.prefix, name)
	if match == 0 {
		return
	}
	edits := []Edit{p.remove}
	for _, path := range imports {
		if _, ok := c.imports[path]; ok {
			continue
		}
		edit, err := importInsertEdit(c.path, c.text, c.opts.Local, path[strings.LastIndexByte(path, '/')+1:], path)
		if err != nil {
			return
		}
		edits = append(edits, edit)
	}
	c.candidates = append(c.candidates, candidate{
		label: name + "!", kind: KindSnippet, score: stdScore * 0.5 * match,
		insert: text, snippet: true, filter: name, detail: detail, edits: edits,
	})
}

// pkg returns the name the file refers to the standard package path by.
func (p *postfix) pkg(path string) string {
	if name, ok := p.c.imports[path]; ok {
		return name + "."
	}
	return path[strings.LastIndexByte(path, '/')+1:] + "."
}

// fresh returns name, or name with a number, not yet in use at the cursor.
func (p *postfix) fresh(name string) string {
	candidate := name
	for i := 2; ; i++ {
		_, obj := p.c.lookup(candidate)
		if obj == nil || obj.Parent() == types.Universe {
			return candidate
		}
		candidate = name + strconv.Itoa(i)
	}
}

// collectPostfix adds postfix snippets applying to the value of sel.X.
func (c *completer) collectPostfix(sel *ast.SelectorExpr, t types.Type) {
	if !c.opts.Snippets || !c.opts.Postfix {
		return
	}
	p, ok := c.newPostfix(sel, t)
	if !ok {
		return
	}
	p.common()
	p.byType()
	p.errorResults()
}

func (c *completer) newPostfix(sel *ast.SelectorExpr, t types.Type) (*postfix, bool) {
	start, end, ok := c.view.origSpan(sel.X)
	if !ok || end > len(c.text) || start >= end {
		return nil, false
	}
	p := &postfix{
		c:      c,
		x:      escapeSnippet(string(c.text[start:end])),
		t:      t,
		remove: Edit{Range: Range{StartOffset: start, EndOffset: c.identStart}},
	}
	if len(c.view.path) > 2 {
		if stmt, ok := c.view.path[2].(*ast.ExprStmt); ok {
			p.stmt = stmt.X == ast.Expr(sel)
		}
	}
	switch x := ast.Unparen(sel.X).(type) {
	case *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr, *ast.StarExpr:
		p.assignable = c.addressable(x) || isMapIndex(c, x)
	}
	return p, true
}

// byType adds the snippets the receiver's underlying type allows.
func (p *postfix) byType() {
	switch u := p.t.Underlying().(type) {
	case *types.Slice:
		p.slice(u)
	case *types.Array:
		p.iterate("i", "v")
		p.length()
	case *types.Map:
		p.mapping(u)
	case *types.Chan:
		p.channel(u)
	case *types.Basic:
		p.basic(u)
	}
}

func (p *postfix) channel(ch *types.Chan) {
	p.length()
	if ch.Dir() == types.SendOnly || !p.stmt {
		return
	}
	loop := "for " + p.c.stop(1, p.fresh("e")) + " := range " + p.x + " {\n\t${2:}\n}"
	p.add("range", "range over channel", loop)
	p.add("for", "range over channel", loop)
}

func isMapIndex(c *completer, x ast.Expr) bool {
	ix, ok := x.(*ast.IndexExpr)
	if !ok {
		return false
	}
	t := c.typeOf(ix.X)
	if t == nil {
		return false
	}
	_, ok = t.Underlying().(*types.Map)
	return ok
}

// common adds the snippets that apply to any value. Each is a statement.
func (p *postfix) common() {
	if !p.stmt {
		return
	}
	if tuple, ok := p.t.(*types.Tuple); ok {
		p.tuple(tuple)
		return
	}
	verb := "%v"
	if basic, ok := p.t.Underlying().(*types.Basic); ok && basic.Info()&types.IsString != 0 {
		verb = "%s"
	}
	format := p.pkg("fmt") + "Printf(\"" + strings.ReplaceAll(p.x, "\"", "") + ": " + verb + "\\\\n\", " + p.x + ")"
	p.add("print", "print to stdout", format, "fmt")
	p.add("var", "assign to a variable", p.c.stop(1, p.fresh(shortName(p.t)))+" := "+p.x)
	if nillable(p.t) {
		p.add("ifnotnil", "if not nil", "if "+p.x+" != nil {\n\t${1:}\n}")
	}
}

// tuple adds the snippets for a call returning several results.
func (p *postfix) tuple(tuple *types.Tuple) {
	if !p.stmt {
		return
	}
	names := make([]string, tuple.Len())
	used := map[string]int{}
	for i := range names {
		name := shortName(tuple.At(i).Type())
		names[i] = p.c.stop(i+1, p.fresh(numbered(used, name)))
	}
	p.add("var", "assign to variables", strings.Join(names, ", ")+" := "+p.x)
}

// errorResults adds the snippets assigning a call's error and checking it.
func (p *postfix) errorResults() {
	if !p.stmt {
		return
	}
	var results []types.Type
	if tuple, ok := p.t.(*types.Tuple); ok {
		for v := range tuple.Variables() {
			results = append(results, v.Type())
		}
	} else {
		results = []types.Type{p.t}
	}
	errType := types.Universe.Lookup(errorName).Type()
	if len(results) == 0 || !types.Identical(results[len(results)-1], errType) {
		return
	}
	body, _, ok := p.c.errorHandling(errVarName)
	if !ok {
		body = "${1:}"
	}
	names := make([]string, len(results))
	for i := range len(results) - 1 {
		names[i] = shortName(results[i])
	}
	names[len(results)-1] = errVarName
	lhs := strings.Join(names, ", ")
	p.add("iferr", "check the error", "if "+lhs+" := "+p.x+"; err != nil {\n\t"+body+"\n}")
	p.add("variferr", "assign and check the error", lhs+" := "+p.x+"\nif err != nil {\n\t"+body+"\n}")
}

func (p *postfix) length() {
	p.add(builtinLen, "len(s)", "len("+p.x+")")
}

// iterate adds the loops over an indexable receiver.
func (p *postfix) iterate(index, value string) {
	if !p.stmt {
		return
	}
	i, v := p.fresh(index), p.fresh(value)
	p.add("for", "range by index", "for "+p.c.stop(1, i)+" := range "+p.x+" {\n\t${2:}\n}")
	p.add("forr", "range by index and value", "for "+p.c.stop(1, i)+", "+p.c.stop(2, v)+" := range "+p.x+" {\n\t${3:}\n}")
	p.add("range", "range over values", "for "+p.c.stop(1, "_")+", "+p.c.stop(2, v)+" := range "+p.x+" {\n\t${3:}\n}")
}

func (p *postfix) slice(s *types.Slice) {
	p.length()
	p.add("last", "last element", p.x+"[len("+p.x+")-1]")
	p.iterate("i", "v")
	if !p.stmt {
		p.add("append", "append to slice", "append("+p.x+", ${1:})")
		return
	}
	p.add("reverse", "reverse in place", p.pkg("slices")+"Reverse("+p.x+")", "slices")
	p.add("sort", "sort in place", p.pkg("sort")+"Slice("+p.x+", func(i, j int) bool {\n\t${1:}\n})", "sort")
	if p.assignable {
		p.add("append", "append and reassign", p.x+" = append("+p.x+", ${1:})")
		name := p.fresh(shortName(p.t) + "Copy")
		if i := strings.LastIndexByte(p.x, '.'); i < 0 {
			name = p.fresh(p.x + "Copy")
		}
		if elem, _, ok := p.c.typeString(s.Elem()); ok {
			p.add("copy", "duplicate slice",
				p.c.stop(1, name)+" := make([]"+escapeSnippet(elem)+", len("+p.x+"))\ncopy("+p.c.stop(1, name)+", "+p.x+")")
		}
	}
}

func (p *postfix) mapping(m *types.Map) {
	p.length()
	if !p.stmt {
		return
	}
	k, v := p.fresh("k"), p.fresh("v")
	p.add("for", "range over keys", "for "+p.c.stop(1, k)+" := range "+p.x+" {\n\t${2:}\n}")
	p.add("forr", "range over keys and values", "for "+p.c.stop(1, k)+", "+p.c.stop(2, v)+" := range "+p.x+" {\n\t${3:}\n}")
	p.add("range", "range over map", "for "+p.c.stop(1, k)+", "+p.c.stop(2, v)+" := range "+p.x+" {\n\t${3:}\n}")
	p.add("clear", "delete all entries", "clear("+p.x+")")
	if key, _, ok := p.c.typeString(m.Key()); ok {
		keys := p.fresh("keys")
		p.add("keys", "slice of the keys",
			p.c.stop(1, keys)+" := make([]"+escapeSnippet(key)+", 0, len("+p.x+"))\nfor "+k+" := range "+p.x+" {\n\t"+p.c.stop(1, keys)+" = append("+p.c.stop(1, keys)+", "+k+")\n}")
	}
}

// basic adds the snippets for strings and integers.
func (p *postfix) basic(b *types.Basic) {
	switch {
	case b.Info()&types.IsString != 0:
		p.length()
		p.add("split", "strings.Split", p.pkg("strings")+"Split("+p.x+", \""+p.c.stop(1, ",")+"\")", "strings")
		p.add("tobytes", "convert to bytes", "[]byte("+p.x+")")
		if p.stmt {
			p.add("for", "range over runes", "for "+p.c.stop(1, p.fresh("i"))+", "+p.c.stop(2, p.fresh("r"))+" := range "+p.x+" {\n\t${3:}\n}")
		}
	case b.Info()&types.IsInteger != 0 && p.stmt:
		p.add("for", "count up to", "for "+p.c.stop(1, p.fresh("i"))+" := range "+p.x+" {\n\t${2:}\n}")
		p.add("tostring", "strconv.Itoa", p.pkg("strconv")+"Itoa("+p.x+")", "strconv")
	}
}
