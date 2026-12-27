package langfeat

import (
	"bytes"
	"go/ast"
	"go/token"
	"strings"
)

// keyword adds kw as a candidate if the typed text matches it.
func (c *completer) keyword(score float64, kw string) {
	if match := matchScore(c.prefix, kw); match > 0 {
		c.candidates = append(c.candidates, candidate{label: kw, kind: KindKeyword, score: score * match})
	}
}

func (c *completer) addKeywords(score float64, kws ...string) {
	for _, kw := range kws {
		c.keyword(score, kw)
	}
}

// collectTopLevelKeywords offers what can start a declaration here.
func (c *completer) collectTopLevelKeywords() {
	c.addKeywords(stdScore, "func", "type", "var", "const")
	for _, d := range c.file.Decls {
		if gen, ok := d.(*ast.GenDecl); ok && gen.Tok == token.IMPORT {
			continue
		}
		if c.tf.Offset(d.Pos()) < c.identStart {
			return // imports only precede other declarations
		}
		break
	}
	c.keyword(stdScore, "import")
}

// collectKeywords offers the keywords valid where the cursor is: those
// naming a type in a type position, and those starting or continuing a
// statement at its start.
func (c *completer) collectKeywords() {
	if c.exp.wantType {
		if c.exp.constrainsTypes() {
			return
		}
		// Named types are wanted far more often than type literals, except
		// where a type is being declared.
		structScore, otherScore := stdScore*0.5, stdScore*0.6
		if len(c.view.path) > 1 {
			if _, ok := c.view.path[1].(*ast.TypeSpec); ok {
				structScore, otherScore = stdScore*1.5, stdScore
			}
		}
		c.addKeywords(structScore, "struct", "interface")
		c.addKeywords(otherScore, "func", "map", "chan")
		return
	}
	if !c.atStatementStart() {
		return
	}
	c.collectStatementKeywords()
}

// atStatementStart reports whether the identifier at the cursor begins a
// statement.
func (c *completer) atStatementStart() bool {
	p := c.view.path
	if len(p) < 3 || c.view.ident == nil {
		return false
	}
	stmt, ok := p[1].(*ast.ExprStmt)
	if !ok || stmt.X != ast.Expr(c.view.ident) {
		return false
	}
	switch n := p[2].(type) {
	case *ast.BlockStmt, *ast.LabeledStmt:
		return true
	case *ast.CaseClause:
		return c.view.beforeCursor(n.Colon)
	case *ast.CommClause:
		return c.view.beforeCursor(n.Colon)
	}
	return false
}

func (c *completer) collectStatementKeywords() {
	inFunc := c.collectFlowKeywords()
	if !inFunc {
		return
	}
	c.addKeywords(stdScore, "const", "defer", "for", "go", "goto", "if", "select", "switch", "type", "var")
	if match := matchScore(c.prefix, "return"); match > 0 {
		cand := candidate{label: "return", kind: KindKeyword, score: stdScore * match}
		if results, _ := c.enclosingResults(); len(results) > 0 && results[0].name == "" {
			cand.insert = "return "
		}
		c.candidates = append(c.candidates, cand)
	}
}

// collectFlowKeywords adds the keywords that depend on the statements around
// the cursor, up to the nearest function, and reports whether there is one.
func (c *completer) collectFlowKeywords() (inFunc bool) {
	var breakable, loop, sawSwitch bool
	p := c.view.path
walk:
	for i, n := range p {
		switch s := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			breakable, loop = true, true
		case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			breakable = true
			if !sawSwitch {
				sawSwitch = true
				c.addClauseKeywords(s)
			}
		case *ast.CaseClause:
			if i+2 < len(p) && c.canFallthrough(s, p[i+2]) {
				c.keyword(stdScore, "fallthrough")
			}
		case *ast.FuncDecl, *ast.FuncLit:
			inFunc = true
			break walk
		}
	}
	if breakable {
		c.keyword(stdScore, "break")
	}
	if loop {
		c.keyword(stdScore, "continue")
	}
	return inFunc
}

// addClauseKeywords offers the clauses the switch or select sw can take.
func (c *completer) addClauseKeywords(sw ast.Node) {
	c.keyword(highScore, "case")
	if !hasDefaultClause(sw) {
		c.keyword(highScore, "default")
	}
}

// canFallthrough reports whether the statement being typed in clause may be
// "fallthrough", which only an expression switch's clauses before the last
// one allow.
func (c *completer) canFallthrough(clause *ast.CaseClause, parent ast.Node) bool {
	sw, ok := parent.(*ast.SwitchStmt)
	if !ok || len(sw.Body.List) == 0 {
		return false
	}
	return sw.Body.List[len(sw.Body.List)-1] != ast.Stmt(clause)
}

func hasDefaultClause(n ast.Node) bool {
	var body *ast.BlockStmt
	switch s := n.(type) {
	case *ast.SwitchStmt:
		body = s.Body
	case *ast.TypeSwitchStmt:
		body = s.Body
	case *ast.SelectStmt:
		body = s.Body
	}
	if body == nil {
		return false
	}
	for _, stmt := range body.List {
		switch clause := stmt.(type) {
		case *ast.CaseClause:
			if clause.List == nil {
				return true
			}
		case *ast.CommClause:
			if clause.Comm == nil {
				return true
			}
		}
	}
	return false
}

// lineBefore returns the text of the cursor's line up to the identifier.
func (c *completer) lineBefore() string {
	start := bytes.LastIndexByte(c.text[:c.identStart], '\n') + 1
	return strings.TrimSpace(string(c.text[start:c.identStart]))
}

// previousLine returns the last non-blank line above the cursor's.
func (c *completer) previousLine() string {
	end := bytes.LastIndexByte(c.text[:c.identStart], '\n')
	for end >= 0 {
		start := bytes.LastIndexByte(c.text[:end], '\n') + 1
		if line := strings.TrimSpace(string(c.text[start:end])); line != "" {
			return line
		}
		end = start - 1
	}
	return ""
}

// collectFromLine handles the positions whose half-typed form the parser
// discards, recognized from the text of the line instead. It reports whether
// the cursor is at one.
func (c *completer) collectFromLine() bool {
	before := c.lineBefore()
	switch {
	case before == "}" && c.closesIfBody():
		c.keyword(highScore, "else")
		return true
	case before == "" && opensSwitch(c.previousLine()):
		c.addKeywords(caseScore, "case", "default")
		return true
	case strings.HasPrefix(before, "for ") && (strings.HasSuffix(before, ":=") || strings.HasSuffix(before, " =")):
		c.keyword(highScore, "range")
		return false
	}
	return false
}

func opensSwitch(line string) bool {
	return strings.HasSuffix(line, "{") &&
		(strings.HasPrefix(line, "switch ") || line == "switch {" || line == "select {")
}

// closesIfBody reports whether the brace before the cursor ends the body of
// an if statement that has no else.
func (c *completer) closesIfBody() bool {
	brace := bytes.LastIndexByte(c.text[:c.identStart], '}')
	if brace < 0 {
		return false
	}
	end := posAt(c.tf, brace+1)
	found := false
	ast.Inspect(c.file, func(n ast.Node) bool {
		if s, ok := n.(*ast.IfStmt); ok && s.Body.End() == end {
			found = true
		}
		return !found
	})
	return found
}
