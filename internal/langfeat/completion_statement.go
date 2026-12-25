package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"
)

// collectStatements adds completions that write a whole statement.
func (c *completer) collectStatements() {
	if !c.opts.Snippets || c.view.ident == nil {
		return
	}
	c.addErrorCheck()
	c.addReturnValues()
	c.addAppend()
}

// previousStatement returns the statement preceding the one at the cursor in
// the same block.
func (c *completer) previousStatement() ast.Stmt {
	for i, n := range c.view.path {
		var list []ast.Stmt
		switch b := n.(type) {
		case *ast.BlockStmt:
			list = b.List
		case *ast.CaseClause:
			list = b.Body
		case *ast.CommClause:
			list = b.Body
		default:
			continue
		}
		if i == 0 {
			return nil
		}
		for k, stmt := range list {
			if ast.Node(stmt) == c.view.path[i-1] && k > 0 {
				return list[k-1]
			}
		}
		return nil
	}
	return nil
}

// addErrorCheck offers "if err != nil { ... }" after a statement assigning
// an error.
func (c *completer) addErrorCheck() {
	if !c.opts.Placeholders {
		return
	}
	errName, ok := c.assignedError()
	if !ok {
		return
	}
	match, needsIf := c.errorCheckPosition(errName)
	if match == 0 {
		return
	}
	body, action, ok := c.errorHandling(errName)
	if !ok {
		return
	}
	head := errName + " != nil {\n\t"
	label := errName + " != nil { " + action + " }"
	filter := errName
	if needsIf {
		head, label, filter = "if "+head, "if "+label, "if"
	}
	c.candidates = append(c.candidates, candidate{
		label: label, kind: KindSnippet, score: highScore * match,
		insert: head + body + "\n}", snippet: true, filter: filter,
	})
}

// assignedError returns the name of the error variable the preceding
// statement assigns last.
func (c *completer) assignedError() (string, bool) {
	assign, ok := c.previousStatement().(*ast.AssignStmt)
	if !ok || len(assign.Lhs) == 0 {
		return "", false
	}
	last, ok := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)
	if !ok || last.Name == "_" {
		return "", false
	}
	obj := c.objectOf(last)
	if obj == nil || !types.Identical(obj.Type(), types.Universe.Lookup(errorName).Type()) {
		return "", false
	}
	return last.Name, true
}

// errorCheckPosition rates the typed text where an error check can be
// written: at the start of a statement, or as the condition of an "if"
// already typed. The score is 0 anywhere else.
func (c *completer) errorCheckPosition(errName string) (match float64, needsIf bool) {
	if c.atStatementStart() {
		return matchScore(c.prefix, "if"), true
	}
	if len(c.view.path) > 1 {
		if s, ok := c.view.path[1].(*ast.IfStmt); ok && s.Cond == ast.Expr(c.view.ident) {
			return matchScore(c.prefix, errName), false
		}
	}
	return 0, false
}

// errorHandling returns the body of an error check in the enclosing
// function, as a snippet and as a label: a return of the error with zero
// values before it, or a test failure.
func (c *completer) errorHandling(errName string) (snippet, label string, ok bool) {
	results, ok := c.enclosingResults()
	if !ok {
		return "", "", false
	}
	n := len(results)
	if n > 0 && results[n-1].typ != nil && types.Identical(results[n-1].typ, types.Universe.Lookup(errorName).Type()) {
		var values strings.Builder
		for _, r := range results[:n-1] {
			values.WriteString(escapeSnippet(c.zeroValue(r.typ)))
			values.WriteString(", ")
		}
		return "return " + values.String() + "${1:" + errName + "}", "return " + errName, true
	}
	if name := c.testParam(); name != "" {
		call := name + ".Fatal(" + errName + ")"
		return call, call, true
	}
	return "", "", false
}

// testParam returns the name of the enclosing function's *testing.T, B or F
// parameter, or "".
func (c *completer) testParam() string {
	for _, n := range c.view.path {
		var ft *ast.FuncType
		switch f := n.(type) {
		case *ast.FuncDecl:
			ft = f.Type
		case *ast.FuncLit:
			ft = f.Type
		default:
			continue
		}
		for _, field := range ft.Params.List {
			ptr, ok := c.typeOf(field.Type).(*types.Pointer)
			if !ok || len(field.Names) == 0 || field.Names[0].Name == "_" {
				continue
			}
			if named, ok := ptr.Elem().(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "testing" {
				return field.Names[0].Name
			}
		}
	}
	return ""
}

// zeroValue writes the zero value of t.
func (c *completer) zeroValue(t types.Type) string {
	if t == nil {
		return nilName
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return identFalse
		case u.Info()&types.IsNumeric != 0:
			return "0"
		case u.Info()&types.IsString != 0:
			return `""`
		}
		return nilName
	case *types.Struct, *types.Array:
		if _, isParam := types.Unalias(t).(*types.TypeParam); !isParam {
			return types.TypeString(t, c.qualifier) + "{}"
		}
	}
	if _, isParam := types.Unalias(t).(*types.TypeParam); isParam {
		return "*new(" + types.TypeString(t, c.qualifier) + ")"
	}
	return nilName
}

// addReturnValues offers "return" with a zero value for each result.
func (c *completer) addReturnValues() {
	if !c.opts.Placeholders || !c.atStatementStart() {
		return
	}
	match := matchScore(c.prefix, "return")
	results, ok := c.enclosingResults()
	if match == 0 || !ok || len(results) == 0 {
		return
	}
	labels := make([]string, len(results))
	holes := make([]string, len(results))
	for i, r := range results {
		labels[i] = c.zeroValue(r.typ)
		holes[i] = "${" + strconv.Itoa(i+1) + ":" + escapeSnippet(labels[i]) + "}"
	}
	c.candidates = append(c.candidates, candidate{
		label: "return " + strings.Join(labels, ", "), kind: KindSnippet, score: (stdScore - 0.01) * match,
		insert: "return " + strings.Join(holes, ", "), snippet: true, filter: "return",
	})
}

// addAppend offers "append(xs, )" where a slice is assigned to, and "xs =
// append(xs, )" where the best candidate for a statement is a slice.
func (c *completer) addAppend() {
	if len(c.view.path) < 2 {
		return
	}
	if assign, ok := c.view.path[1].(*ast.AssignStmt); ok {
		c.addAppendValue(assign)
		return
	}
	c.addAppendStatement()
}

func (c *completer) addAppendValue(assign *ast.AssignStmt) {
	match := matchScore(c.prefix, builtinAppend)
	j := nodeIndex(assign.Rhs, c.view.ident)
	if match == 0 || j < 0 || j >= len(assign.Lhs) || assign.Tok == token.ADD_ASSIGN {
		return
	}
	if _, ok := underlyingOf(c.typeOf(assign.Lhs[j])).(*types.Slice); !ok {
		return
	}
	name := types.ExprString(assign.Lhs[j])
	c.candidates = append(c.candidates, candidate{
		label: builtinAppend + "(" + name + ", )", kind: KindFunc, score: highScore * typedFactor * match, typed: true,
		insert: builtinAppend + "(" + escapeSnippet(name) + ", ${1:})", snippet: true, filter: builtinAppend,
	})
}

// statementBase returns, if the cursor begins a statement, the selector base
// typed before it, with its dot.
func (c *completer) statementBase() (string, bool) {
	p := c.view.path
	sel, ok := p[1].(*ast.SelectorExpr)
	if !ok {
		return "", c.atStatementStart()
	}
	if len(p) < 3 {
		return "", false
	}
	if _, ok := p[2].(*ast.ExprStmt); !ok {
		return "", false
	}
	return types.ExprString(sel.X) + ".", true
}

func (c *completer) addAppendStatement() {
	base, ok := c.statementBase()
	if !ok {
		return
	}
	best, ok := c.leader()
	offer := ok && c.prefix != "" && best.isSlice() && best.obj.Name() == best.label
	// Which slice leads, and so has its append offered, depends on what is
	// typed.
	offered := 0
	if offer {
		offered = 1
	}
	if c.countSlices() > offered {
		c.incomplete = true
	}
	if !offer {
		return
	}
	name, full := best.label, base+best.label
	c.candidates = append(c.candidates, candidate{
		label: name + " = " + builtinAppend + "(" + full + ", )", kind: KindFunc, score: best.score * 0.99,
		insert: name + " = " + builtinAppend + "(" + escapeSnippet(full) + ", ${1:})", snippet: true, filter: name,
	})
}

// countSlices returns how many candidates are slices named directly.
func (c *completer) countSlices() int {
	n := 0
	for i := range c.candidates {
		if cand := &c.candidates[i]; cand.isSlice() && cand.obj.Name() == cand.label {
			n++
		}
	}
	return n
}

// leader returns the candidate scoring above all others, if one does.
func (c *completer) leader() (candidate, bool) {
	if len(c.candidates) == 0 {
		return candidate{}, false
	}
	best, tied := 0, false
	for i := 1; i < len(c.candidates); i++ {
		switch score := c.candidates[i].score; {
		case score > c.candidates[best].score:
			best, tied = i, false
		case score == c.candidates[best].score:
			tied = true
		}
	}
	return c.candidates[best], !tied
}
