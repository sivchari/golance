package langfeat

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// placeholderName stands in for the identifier at the cursor in a
// syntaxView.
const placeholderName = "__golance_cursor__"

// viewHeader makes a lone top-level declaration parseable.
const viewHeader = "package p\n"

// syntaxView is a repaired parse of the top-level declaration around the
// cursor: the identifier there is replaced by placeholderName and unclosed
// syntax on the cursor's line is closed, so that the context of a half-typed
// line survives parsing. Its nodes carry no type information; origSpan maps
// them back to the checked source.
type syntaxView struct {
	tf    *token.File
	file  *ast.File
	ident *ast.Ident // the placeholder, nil if the parser dropped it
	path  []ast.Node // enclosing nodes, innermost first

	identStart int // original offset of the replaced identifier
	identEnd   int
	phStart    int // view offset of the placeholder
	phEnd      int // view offset just past the placeholder and any repair
	base       int // original offset minus view offset, before phStart
}

// newSyntaxView parses the declaration of text enclosing the identifier
// spanning [identStart, identEnd).
func newSyntaxView(text []byte, identStart, identEnd int) *syntaxView {
	start, end := declBounds(text, identStart, identEnd)
	header := viewHeader
	if bytes.HasPrefix(text[start:], []byte("package ")) {
		header = ""
	}
	insert := placeholderName + repairAt(text, identStart, identEnd)

	var src bytes.Buffer
	src.Grow(len(header) + end - start + len(insert))
	src.WriteString(header)
	src.Write(text[start:identStart])
	phStart := src.Len()
	src.WriteString(insert)
	phEnd := src.Len()
	src.Write(text[identEnd:end])

	fset := token.NewFileSet()
	// The error is expected for half-typed code; the partial AST is what
	// this is after.
	file, _ := parser.ParseFile(fset, "view.go", src.Bytes(), parser.AllErrors|parser.SkipObjectResolution)

	v := &syntaxView{
		file:       file,
		identStart: identStart,
		identEnd:   identEnd,
		phStart:    phStart,
		phEnd:      phEnd,
		base:       start - len(header),
	}
	if file == nil || !file.FileStart.IsValid() {
		return v
	}
	v.tf = fset.File(file.FileStart)
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == placeholderName {
			v.ident = id
		}
		return v.ident == nil
	})
	if v.ident != nil {
		v.path, _ = astutil.PathEnclosingInterval(file, v.ident.Pos(), v.ident.End())
		// PathEnclosingInterval may stop at the identifier's parent when
		// both span the same bytes.
		if len(v.path) > 0 && v.path[0] != ast.Node(v.ident) {
			v.path = append([]ast.Node{v.ident}, v.path...)
		}
		return v
	}
	pos := posAt(v.tf, phStart)
	v.path, _ = astutil.PathEnclosingInterval(file, pos, pos)
	return v
}

// origSpan returns the offsets in the checked source that n covers, or
// ok=false if it starts or ends inside text the view added.
func (v *syntaxView) origSpan(n ast.Node) (start, end int, ok bool) {
	start, ok = v.origOffset(v.tf.Offset(n.Pos()), false)
	if !ok {
		return 0, 0, false
	}
	end, ok = v.origOffset(v.tf.Offset(n.End()), true)
	return start, end, ok
}

func (v *syntaxView) origOffset(off int, isEnd bool) (int, bool) {
	switch {
	case off <= v.phStart:
		return off + v.base, true
	case off >= v.phEnd:
		return off + v.base - (v.phEnd - v.phStart) + (v.identEnd - v.identStart), true
	case isEnd && off == v.phStart+len(placeholderName):
		return v.identEnd, true
	default:
		return 0, false
	}
}

// containsCursor reports whether n spans the placeholder.
func (v *syntaxView) containsCursor(n ast.Node) bool {
	return v.tf.Offset(n.Pos()) <= v.phStart && v.phStart < v.tf.Offset(n.End())
}

// beforeCursor reports whether pos in the view precedes the placeholder.
func (v *syntaxView) beforeCursor(pos token.Pos) bool {
	return pos.IsValid() && v.tf.Offset(pos) < v.phStart
}

// declKeywords start a top-level declaration when at column zero.
var declKeywords = []string{"func ", "type ", "var ", "const ", "import ", "package ", "var(", "type(", "const(", "import("}

func startsDecl(line []byte) bool {
	for _, kw := range declKeywords {
		if bytes.HasPrefix(line, []byte(kw)) {
			return true
		}
	}
	return false
}

// declBounds returns the span of the top-level declaration around
// [identStart, identEnd), relying on gofmt's layout, which keeps top-level
// declarations and only them at column zero. Unformatted code yields a
// wider span, which only costs parsing time.
func declBounds(text []byte, identStart, identEnd int) (start, end int) {
	start = bytes.LastIndexByte(text[:identStart], '\n') + 1
	for start > 0 && !startsDecl(text[start:]) {
		start = bytes.LastIndexByte(text[:start-1], '\n') + 1
	}
	end = identEnd
	for {
		nl := bytes.IndexByte(text[end:], '\n')
		if nl < 0 {
			return start, len(text)
		}
		end += nl + 1
		if startsDecl(text[end:]) {
			return start, end
		}
	}
}

// repairAt returns the text to add after the placeholder so that the
// cursor's line parses: the brackets it leaves open, the colon of a case
// clause, the body of a block statement, or the parentheses go and defer
// require.
func repairAt(text []byte, identStart, identEnd int) string {
	lineStart := bytes.LastIndexByte(text[:identStart], '\n') + 1
	lineEnd := len(text)
	if nl := bytes.IndexByte(text[identEnd:], '\n'); nl >= 0 {
		lineEnd = identEnd + nl
	}
	before := strings.TrimSpace(string(text[lineStart:identStart]))
	after := strings.TrimSpace(string(text[identEnd:lineEnd]))

	open := openBrackets(before, after)
	word, _, _ := strings.Cut(before, " ")
	switch {
	case word == "case":
		if !strings.Contains(after, ":") {
			return open + ":"
		}
	case word == "if" || word == "for" || word == "switch" || word == "select" || strings.HasPrefix(before, "} else if "):
		return repairHeader(word, before, after, open)
	case word == "go" || word == "defer":
		if !strings.Contains(after, "(") {
			return "()" + open
		}
	case word != token.FUNC.String() && strings.HasSuffix(after, "{"):
		return "" // a literal goes on in later lines, which close the brackets
	}
	return open
}

// repairHeader completes the header of a statement taking a block, keyword
// being the first word of its line.
func repairHeader(keyword, before, after, open string) string {
	// "if a, ok := x" is not a statement until its condition follows.
	if keyword != "for" && keyword != "select" && lacksCondition(before+" x "+after) {
		open += "; true"
	}
	if !strings.Contains(after, "{") && !strings.HasSuffix(before, "{") {
		return open + " {}"
	}
	return open
}

// lacksCondition reports whether the "if" or "switch" header assigns
// without going on to a condition. A type switch's guard needs none.
func lacksCondition(header string) bool {
	var sc scanner.Scanner
	fset := token.NewFileSet()
	sc.Init(fset.AddFile("", fset.Base(), len(header)), []byte(header), nil, 0)
	assigns, depth := false, 0
	var last token.Token
	for {
		_, tok, lit := sc.Scan()
		switch tok {
		case token.EOF:
			return assigns
		case token.LPAREN, token.LBRACK:
			depth++
			if last == token.PERIOD && tok == token.LPAREN {
				return false
			}
		case token.RPAREN, token.RBRACK:
			depth--
		case token.DEFINE, token.ASSIGN:
			assigns = assigns || depth == 0
		case token.SEMICOLON:
			if lit == ";" {
				return false
			}
		}
		last = tok
	}
}

// openBrackets returns the closers for the parentheses and square brackets
// opened in before and closed neither there nor in after. It returns none if
// after leaves one of its own open: the statement goes on in later lines,
// which close them.
func openBrackets(before, after string) string {
	// own holds what after opens, open what before did.
	var open, own []byte
	for i, s := range [2]string{before, after} {
		var sc scanner.Scanner
		fset := token.NewFileSet()
		sc.Init(fset.AddFile("", fset.Base(), len(s)), []byte(s), nil, 0)
		stack := &open
		if i == 1 {
			stack = &own
		}
		for _, tok, _ := sc.Scan(); tok != token.EOF; _, tok, _ = sc.Scan() {
			switch tok {
			case token.LPAREN:
				*stack = append(*stack, ')')
			case token.LBRACK:
				*stack = append(*stack, ']')
			case token.RPAREN, token.RBRACK:
				switch {
				case len(*stack) > 0:
					*stack = (*stack)[:len(*stack)-1]
				case len(open) > 0:
					open = open[:len(open)-1]
				}
			}
		}
	}
	if len(own) > 0 {
		return ""
	}
	slices.Reverse(open)
	return string(open)
}

// tokenAt returns the kind of the token of text containing the byte at
// offset, or token.ILLEGAL if offset lies between tokens. The position just
// past a line comment or an unterminated literal counts as inside it.
func tokenAt(text []byte, offset int) token.Token {
	var sc scanner.Scanner
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(text))
	sc.Init(tf, text, nil, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		start := tf.Offset(pos)
		if tok == token.EOF || start >= offset {
			return token.ILLEGAL
		}
		length := len(lit)
		if length == 0 {
			length = len(tok.String())
		}
		switch end := start + length; {
		case offset < end:
			return tok
		case offset == end && tok == token.COMMENT && strings.HasPrefix(lit, "//"):
			return tok
		case offset == end && (tok == token.STRING || tok == token.CHAR) && !closedLiteral(lit):
			return tok
		}
	}
}

// closedLiteral reports whether the string or rune literal lit ends with the
// quote it starts with.
func closedLiteral(lit string) bool {
	return len(lit) >= 2 && lit[len(lit)-1] == lit[0]
}
