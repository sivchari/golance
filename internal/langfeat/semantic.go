package langfeat

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sivchari/golance/internal/check"
)

// TokenKind categorizes a semantic Token, independent of the LSP wire
// encoding. Its value doubles as the token's LSP tokenType index: order
// here must match TokenKindNames, which the server advertises as
// SemanticTokensLegend.TokenTypes.
type TokenKind uint32

// Kinds a Token can have, in gopls's order.
const (
	TokenNamespace TokenKind = iota
	TokenType
	TokenTypeParameter
	TokenParameter
	TokenProperty
	TokenVariable
	TokenFunction
	TokenMethod
	// TokenMacro is a template action.
	TokenMacro
	TokenKeyword
	TokenComment
	TokenString
	TokenNumber
	TokenOperator
	TokenLabel
)

// TokenKindNames are the LSP token type names for each TokenKind, in index
// order.
var TokenKindNames = []string{
	"namespace",
	"type",
	"typeParameter",
	"parameter",
	"property",
	"variable",
	"function",
	"method",
	"macro",
	"keyword",
	"comment",
	"string",
	"number",
	"operator",
	"label",
}

// TokenModifier is a bitset of modifiers on a Token. Bit N corresponds to
// TokenModifierNames[N], the name the server advertises at that position in
// SemanticTokensLegend.TokenModifiers.
type TokenModifier uint32

// Modifiers a Token can carry, in gopls's order, which has no deprecated.
const (
	// ModDefinition marks the occurrence that introduces a symbol.
	ModDefinition TokenModifier = 1 << iota
	// ModReadonly marks a constant and nil.
	ModReadonly
	// ModDefaultLibrary marks a predeclared identifier.
	ModDefaultLibrary
	// ModStatic marks a package-level variable.
	ModStatic
	// ModArray and those after it up to ModStruct name the type constructor
	// of what a symbol's type is.
	ModArray
	ModBool
	ModChan
	// ModFormat marks a directive of a format string.
	ModFormat
	ModInterface
	ModMap
	ModNumber
	ModPointer
	ModSignature
	ModSlice
	ModString
	ModStruct
	// ModShadowing marks a definition hiding another of an outer scope.
	ModShadowing
	// ModDeprecated marks a symbol documented with a "Deprecated:" comment
	// (https://go.dev/wiki/Deprecated), checkable only for symbols declared
	// in the package being queried — see isDeprecated.
	ModDeprecated
)

// TokenModifierNames are the LSP token modifier names for each
// TokenModifier bit, in bit-index order.
var TokenModifierNames = []string{
	"definition",
	"readonly",
	"defaultLibrary",
	"static",
	"array",
	"bool",
	"chan",
	"format",
	"interface",
	"map",
	"number",
	"pointer",
	"signature",
	"slice",
	"string",
	"struct",
	"shadowing",
	"deprecated",
}

// Token is one classified span of source: a byte-offset Range tagged with
// its semantic Kind and Modifiers. Every Token is confined to a single
// line — SemanticTokens splits any lexical token (a block comment or raw
// string literal) that spans more than one line into several single-line
// Tokens, since Encode's delta-line/delta-char encoding assumes that.
type Token struct {
	Range     Range
	Kind      TokenKind
	Modifiers TokenModifier
}

// SemanticTokens classifies file's source into semantic Tokens, sorted by
// Range.StartOffset, as gopls does: keywords, comments and literals come
// from a lexical scan of text, so they are there for a file with parse or
// type errors too, and identifiers from cp's type information. text must be
// exactly the content cp was checked against.
func SemanticTokens(cp *check.CheckedPackage, file string, text []byte) ([]Token, error) {
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}
	if len(text) != tf.Size() {
		return nil, fmt.Errorf("langfeat: text length %d does not match %s size %d", len(text), tf.Name(), tf.Size())
	}

	v := newTokenVisitor(cp, astFile, tf, text)
	ast.Inspect(astFile, v.visit)
	// The walk of the syntax tree visits identifiers in source order unless
	// the file is broken enough to confuse the parser about it.
	if !slices.IsSortedFunc(v.idents, compareStart) {
		slices.SortFunc(v.idents, compareStart)
	}
	return mergeTokens(v.lexicalTokens(), v.idents, text), nil
}

func compareStart(a, b Token) int { return cmp.Compare(a.Range.StartOffset, b.Range.StartOffset) }

// mergeTokens returns the tokens of a and b, each in source order, as one list
// in source order with every token on a single line.
func mergeTokens(a, b []Token, text []byte) []Token {
	out := make([]Token, 0, len(a)+len(b))
	for len(a) > 0 || len(b) > 0 {
		var t Token
		if len(b) == 0 || len(a) > 0 && a[0].Range.StartOffset <= b[0].Range.StartOffset {
			t, a = a[0], a[1:]
		} else {
			t, b = b[0], b[1:]
		}
		out = appendLines(out, t, text)
	}
	return out
}

// tokenVisitor classifies the tokens of one file.
type tokenVisitor struct {
	cp   *check.CheckedPackage
	info *types.Info
	file *ast.File
	tf   *token.File
	text []byte

	stack  []ast.Node
	idents []Token
	// What the lexical scan cannot tell by itself, by offset: the operators
	// of assignments, the import paths, and the format strings' parts.
	assigns map[int]bool
	paths   map[int]bool
	formats map[int][]Token

	mods    map[types.Object]TokenModifier
	imports map[string]*types.PkgName
}

func newTokenVisitor(cp *check.CheckedPackage, file *ast.File, tf *token.File, text []byte) *tokenVisitor {
	v := &tokenVisitor{
		cp: cp, info: cp.Info(), file: file, tf: tf, text: text,
		assigns: make(map[int]bool),
		paths:   make(map[int]bool, len(file.Imports)),
		mods:    make(map[types.Object]TokenModifier),
	}
	for _, spec := range file.Imports {
		v.paths[v.offset(spec.Path.Pos())] = true
	}
	return v
}

func (v *tokenVisitor) offset(pos token.Pos) int { return int(pos) - v.tf.Base() }

// add records the token of kind at the length bytes from pos.
func (v *tokenVisitor) add(pos token.Pos, length int, kind TokenKind, mods TokenModifier) {
	start := v.offset(pos)
	if start < 0 || length <= 0 || start+length > len(v.text) {
		return // a broken file's position
	}
	v.idents = append(v.idents, Token{Range: Range{StartOffset: start, EndOffset: start + length}, Kind: kind, Modifiers: mods})
}

func (v *tokenVisitor) visit(n ast.Node) bool {
	if n == nil {
		v.stack = v.stack[:len(v.stack)-1]
		return true
	}
	switch n := n.(type) {
	case *ast.Ident:
		v.ident(n)
	case *ast.ImportSpec:
		v.importSpec(n)
		return false
	case *ast.CommentGroup:
		return false // the lexical scan has them
	case *ast.AssignStmt:
		v.assigns[v.offset(n.TokPos)] = true
	case *ast.CallExpr:
		v.format(n)
	}
	v.stack = append(v.stack, n)
	return true
}

// importSpec records the name an import goes by: the one written, or else
// the package's name where its path spells it.
func (v *tokenVisitor) importSpec(spec *ast.ImportSpec) {
	if spec.Name != nil {
		if name := spec.Name.Name; name != "_" && name != "." {
			v.add(spec.Name.Pos(), len(name), TokenNamespace, 0)
		}
		return
	}
	pkg := v.info.PkgNameOf(spec)
	if pkg == nil {
		return
	}
	name := pkg.Imported().Name()
	if at := strings.LastIndex(spec.Path.Value, name); at >= 0 {
		v.add(spec.Path.Pos()+token.Pos(at), len(name), TokenNamespace, 0)
	}
}

// format records the parts of call's format string: its directives, and the
// text between them.
func (v *tokenVisitor) format(call *ast.CallExpr) {
	lit, first, ok := formatLiteral(v.info, call)
	if !ok || !strings.Contains(lit.Value, "%") || strings.Contains(lit.Value, "\n") {
		return
	}
	directives, ok := formatDirectives(lit, first)
	if !ok {
		return
	}
	at := v.offset(lit.Pos())
	parts := make([]Token, 0, 2*len(directives)+1)
	add := func(end int, mods TokenModifier) {
		if end > at {
			parts = append(parts, Token{Range: Range{StartOffset: at, EndOffset: end}, Kind: TokenString, Modifiers: mods})
			at = end
		}
	}
	for _, d := range directives {
		add(v.offset(d.start), 0)
		add(v.offset(d.end), ModFormat)
	}
	add(v.offset(lit.End()), 0)
	if v.formats == nil {
		v.formats = make(map[int][]Token)
	}
	v.formats[v.offset(lit.Pos())] = parts
}

// lexicalTokens scans the file's source for keywords, operators, comments,
// and string/number literals, independent of whether the file parses or
// type-checks.
func (v *tokenVisitor) lexicalTokens() []Token {
	var s scanner.Scanner
	s.Init(v.tf, v.text, func(token.Position, string) {}, scanner.ScanComments)

	// Go source has about a token every 8 bytes that is not an identifier.
	toks := make([]Token, 0, len(v.text)/8)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		kind, ok := lexicalKind(tok)
		if !ok {
			continue
		}
		start := v.tf.Offset(pos)
		end := start + lexicalLen(tok, lit)
		switch tok {
		case token.COMMENT:
			toks = v.comment(toks, start, end)
			continue
		case token.STRING:
			if v.paths[start] {
				continue
			}
			if parts, ok := v.formats[start]; ok {
				toks = append(toks, parts...)
				continue
			}
		case token.ASSIGN, token.DEFINE:
			// The "=" of a declaration and the ":=" of a range clause are no
			// operators to gopls.
			if !v.assigns[start] {
				continue
			}
		}
		toks = append(toks, Token{Range: Range{StartOffset: start, EndOffset: end}, Kind: kind})
	}
	return toks
}

// lexicalKind maps a non-identifier go/scanner token to its TokenKind.
// Punctuation (parens, braces, comma, period, semicolon, colon) has no
// token, since editors already render it via ordinary (non-semantic)
// syntax highlighting.
func lexicalKind(tok token.Token) (TokenKind, bool) {
	switch {
	case tok == token.COMMENT:
		return TokenComment, true
	case tok == token.STRING:
		return TokenString, true
	case tok == token.INT || tok == token.FLOAT || tok == token.IMAG || tok == token.CHAR:
		return TokenNumber, true
	case tok.IsKeyword():
		return TokenKeyword, true
	case isOperatorToken(tok):
		return TokenOperator, true
	default:
		return 0, false
	}
}

// isOperatorToken reports whether tok is a genuine operator, as opposed to
// punctuation that go/token.Token.IsOperator also classifies as an
// "operator" (parens, braces, comma, period, semicolon, colon).
func isOperatorToken(tok token.Token) bool {
	switch tok {
	case token.ADD, token.SUB, token.MUL, token.QUO, token.REM,
		token.AND, token.OR, token.XOR, token.SHL, token.SHR, token.AND_NOT,
		token.ADD_ASSIGN, token.SUB_ASSIGN, token.MUL_ASSIGN, token.QUO_ASSIGN, token.REM_ASSIGN,
		token.AND_ASSIGN, token.OR_ASSIGN, token.XOR_ASSIGN, token.SHL_ASSIGN, token.SHR_ASSIGN, token.AND_NOT_ASSIGN,
		token.LAND, token.LOR, token.ARROW, token.INC, token.DEC,
		token.EQL, token.LSS, token.GTR, token.ASSIGN, token.NOT,
		token.NEQ, token.LEQ, token.GEQ, token.DEFINE, token.ELLIPSIS, token.TILDE:
		return true
	default:
		return false
	}
}

// lexicalLen returns tok's source length in bytes: the literal text's own
// length for literals and comments (lit is the raw scanned source, quotes
// and comment markers included), or the token's canonical spelling for
// keywords and operators (token.Token.String() returns exactly that source
// spelling for every non-literal token).
func lexicalLen(tok token.Token, lit string) int {
	switch tok {
	case token.COMMENT, token.STRING, token.CHAR, token.INT, token.FLOAT, token.IMAG:
		return len(lit)
	default:
		return len(tok.String())
	}
}

// appendLines appends t to dst as one Token per line it spans (more than one
// only for a block comment or a raw string literal), since Encode's delta
// encoding assumes every Token is confined to a single line. Zero-length
// pieces (e.g. the line break itself) are dropped.
func appendLines(dst []Token, t Token, text []byte) []Token {
	start, end := t.Range.StartOffset, t.Range.EndOffset
	for {
		n := bytes.IndexByte(text[start:end], '\n')
		if n < 0 {
			break
		}
		if n > 0 {
			dst = append(dst, Token{Range: Range{StartOffset: start, EndOffset: start + n}, Kind: t.Kind, Modifiers: t.Modifiers})
		}
		start += n + 1
	}
	if start < end {
		dst = append(dst, Token{Range: Range{StartOffset: start, EndOffset: end}, Kind: t.Kind, Modifiers: t.Modifiers})
	}
	return dst
}

// ident records the token of id, from what it refers to or, where the check
// knows of nothing, from where it stands.
func (v *tokenVisitor) ident(id *ast.Ident) {
	if id == v.file.Name {
		v.add(id.Pos(), len(id.Name), TokenNamespace, 0)
		return
	}
	var mods TokenModifier
	obj, defines := v.info.Defs[id]
	if obj != nil {
		mods = ModDefinition
	} else {
		obj = v.info.Uses[id]
	}
	var kind TokenKind
	if obj != nil {
		var ok bool
		if kind, ok = objectKind(obj); !ok {
			return
		}
		mods |= v.objectModifiers(obj, kind)
	} else {
		var ok bool
		if kind, mods, ok = v.syntaxToken(id); !ok {
			return
		}
	}
	if defines && v.shadows(id) {
		mods |= ModShadowing
	}
	v.add(id.Pos(), len(id.Name), kind, mods)
}

// objectKind maps obj to its TokenKind.
func objectKind(obj types.Object) (TokenKind, bool) {
	switch o := obj.(type) {
	case *types.PkgName:
		return TokenNamespace, true
	case *types.TypeName:
		if _, ok := types.Unalias(o.Type()).(*types.TypeParam); ok {
			return TokenTypeParameter, true
		}
		return TokenType, true
	case *types.Func:
		if o.Signature().Recv() != nil {
			return TokenMethod, true
		}
		return TokenFunction, true
	case *types.Builtin:
		return TokenFunction, true
	case *types.Const, *types.Nil:
		return TokenVariable, true
	case *types.Var:
		switch o.Kind() {
		case types.RecvVar, types.ParamVar:
			return TokenParameter, true
		case types.FieldVar:
			return TokenProperty, true
		}
		return TokenVariable, true
	case *types.Label:
		return TokenLabel, true
	default:
		return 0, false
	}
}

// objectModifiers returns the modifiers obj has wherever it occurs.
func (v *tokenVisitor) objectModifiers(obj types.Object, kind TokenKind) TokenModifier {
	if m, ok := v.mods[obj]; ok {
		return m
	}
	var m TokenModifier
	if obj.Pkg() == nil {
		m |= ModDefaultLibrary
	}
	m |= typeModifiers(obj.Type())
	switch o := obj.(type) {
	case *types.Const, *types.Nil:
		m |= ModReadonly
	case *types.Var:
		if o.Kind() == types.PackageVar {
			m |= ModStatic
		}
	}
	if canBeDeprecated(kind, obj) && isDeprecated(v.cp, obj) {
		m |= ModDeprecated
	}
	v.mods[obj] = m
	return m
}

// typeModifiers names the type constructor of t, none for a type parameter.
func typeModifiers(t types.Type) TokenModifier {
	if t == nil {
		return 0
	}
	if _, ok := types.Unalias(t).(*types.TypeParam); ok {
		return 0
	}
	switch t := t.Underlying().(type) {
	case *types.Basic:
		return basicModifier(t)
	case *types.Interface:
		return ModInterface
	case *types.Struct:
		return ModStruct
	case *types.Signature:
		return ModSignature
	case *types.Pointer:
		return ModPointer
	case *types.Array:
		return ModArray
	case *types.Map:
		return ModMap
	case *types.Slice:
		return ModSlice
	case *types.Chan:
		return ModChan
	}
	return 0
}

// basicModifier is typeModifiers for a basic type.
func basicModifier(t *types.Basic) TokenModifier {
	switch {
	case t.Kind() == types.String:
		return ModString
	case t.Kind() == types.Bool:
		return ModBool
	case t.Kind() == types.UnsafePointer:
		return ModPointer
	case t.Info()&types.IsNumeric != 0:
		return ModNumber
	}
	return 0
}

// syntaxToken classifies an identifier the check has no object for, "_" or
// one a broken file leaves undeclared, by where it stands.
func (v *tokenVisitor) syntaxToken(id *ast.Ident) (TokenKind, TokenModifier, bool) {
	if len(v.stack) == 0 {
		return 0, 0, false
	}
	// ancestor returns the parent of id for 0, its parent for 1, and so on.
	ancestor := func(up int) ast.Node {
		if up >= len(v.stack) {
			return nil
		}
		return v.stack[len(v.stack)-1-up]
	}
	p := ancestor(0)
	if kind, ok := operandKind(p, id); ok {
		return kind, 0, true
	}
	if sel, ok := p.(*ast.SelectorExpr); ok {
		if call, ok := ancestor(1).(*ast.CallExpr); ok && call.Fun == sel && sel.Sel == id {
			return TokenFunction, 0, true
		}
		return TokenVariable, 0, true
	}
	if field, ok := p.(*ast.Field); ok {
		_, ofInterface := ancestor(2).(*ast.InterfaceType)
		kind, mods := fieldToken(field, id, ofInterface)
		return kind, mods, true
	}
	return declaredToken(p, id)
}

// fieldToken is syntaxToken for a name of the field f or its type.
func fieldToken(f *ast.Field, id *ast.Ident, ofInterface bool) (TokenKind, TokenModifier) {
	switch {
	case id == f.Type:
		return TokenType, 0
	case ofInterface:
		return TokenMethod, ModDefinition
	}
	return TokenVariable, 0
}

// declaredToken is syntaxToken for id under a parent, p, that declares or
// names something by it.
func declaredToken(p ast.Node, id *ast.Ident) (TokenKind, TokenModifier, bool) {
	defined := func(defines bool) TokenModifier {
		if defines {
			return ModDefinition
		}
		return 0
	}
	switch p := p.(type) {
	case *ast.ValueSpec:
		switch {
		case slices.Contains(p.Names, id):
			return TokenVariable, ModDefinition, true
		case slices.Contains(p.Values, ast.Expr(id)):
			return TokenVariable, 0, true
		}
		return TokenType, 0, true
	case *ast.AssignStmt:
		return TokenVariable, defined(p.Tok == token.DEFINE && slices.Contains(p.Lhs, ast.Expr(id))), true
	case *ast.RangeStmt:
		return TokenVariable, defined(p.Tok == token.DEFINE), true
	case *ast.TypeSpec:
		return TokenType, defined(id != p.Type), true
	case *ast.LabeledStmt:
		return TokenLabel, ModDefinition, true
	case *ast.BranchStmt:
		return TokenLabel, 0, true
	case *ast.FuncDecl:
		return TokenFunction, ModDefinition, true
	}
	return 0, 0, false
}

// operandKind is what id is where its parent, p, declares nothing by it.
func operandKind(p ast.Node, id *ast.Ident) (TokenKind, bool) {
	// typeAt picks the kind by whether id stands where the type is written.
	typeAt := func(typ ast.Expr) (TokenKind, bool) {
		if id == typ {
			return TokenType, true
		}
		return TokenVariable, true
	}
	switch p := p.(type) {
	case *ast.BinaryExpr, *ast.UnaryExpr, *ast.ParenExpr, *ast.StarExpr, *ast.IncDecStmt,
		*ast.SliceExpr, *ast.ExprStmt, *ast.IndexExpr, *ast.IndexListExpr, *ast.ReturnStmt,
		*ast.ChanType, *ast.SendStmt, *ast.ForStmt, *ast.IfStmt, *ast.KeyValueExpr,
		*ast.SwitchStmt, *ast.CaseClause:
		return TokenVariable, true
	case *ast.Ellipsis, *ast.MapType:
		return TokenType, true
	case *ast.ArrayType:
		if id == p.Len {
			return TokenVariable, true
		}
		return TokenType, true
	case *ast.CallExpr:
		if id == p.Fun {
			return TokenFunction, true
		}
		return TokenVariable, true
	case *ast.TypeAssertExpr:
		return typeAt(p.Type)
	case *ast.CompositeLit:
		return typeAt(p.Type)
	}
	return 0, false
}

// shadows reports whether the definition id hides a declaration of an outer
// scope. A parameter of a func type without a body has no use to mislead.
func (v *tokenVisitor) shadows(id *ast.Ident) bool {
	obj := v.info.Defs[id]
	if obj == nil {
		return v.shadowsInSwitch(id)
	}
	scope := obj.Parent()
	if scope == nil || scope.Parent() == nil {
		return false
	}
	if _, outer := scope.Parent().LookupParent(id.Name, id.Pos()); outer == nil {
		return false
	}
	for i := len(v.stack) - 1; i > 0; i-- {
		if _, ok := v.stack[i].(*ast.FuncType); ok {
			switch v.stack[i-1].(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				return true
			}
			return false
		}
	}
	return true
}

// shadowsInSwitch is shadows for the variable a type switch declares, which
// has no object of its own.
func (v *tokenVisitor) shadowsInSwitch(id *ast.Ident) bool {
	for i := len(v.stack) - 1; i >= 0; i-- {
		stmt, ok := v.stack[i].(*ast.TypeSwitchStmt)
		if !ok {
			continue
		}
		assign, ok := stmt.Assign.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) == 0 || assign.Lhs[0] != id || v.info.Scopes[stmt] == nil {
			return false
		}
		_, outer := v.info.Scopes[stmt].LookupParent(id.Name, id.Pos())
		return outer != nil
	}
	return false
}

// isPackageLevel reports whether obj is declared directly in its
// package's scope, as opposed to a local (function-body) scope.
func isPackageLevel(obj types.Object) bool {
	pkg := obj.Pkg()
	return pkg != nil && obj.Parent() == pkg.Scope()
}

// canBeDeprecated reports whether kind is a symbol kind that can carry its
// own "Deprecated:" doc comment. Parameters, type parameters, labels and
// local variables have no declaring node of their own for docForObject to
// search from — it would instead fall back to the doc comment of whatever
// declaration enclosing them happens to have one (e.g. the func they are
// declared in), misattributing that declaration's deprecation to them.
func canBeDeprecated(kind TokenKind, obj types.Object) bool {
	switch kind {
	case TokenParameter, TokenTypeParameter, TokenLabel:
		return false
	case TokenVariable:
		return isPackageLevel(obj)
	default:
		return true
	}
}

// isDeprecated reports whether obj's doc comment follows the "Deprecated:"
// convention (https://go.dev/wiki/Deprecated). Only checkable for objects
// declared in cp's own package — docForObject returns "" for anything
// else, since only export data (no source) is available for it.
func isDeprecated(cp *check.CheckedPackage, obj types.Object) bool {
	const marker = "Deprecated:"
	// Hardly any declaration says so: that is told from the comments around
	// it, without looking into it.
	file := declaringFile(cp, obj)
	if file == nil || !mentionsAround(file, obj.Pos(), marker) {
		return false
	}
	return strings.Contains(docForObject(cp, obj), marker)
}

// TokenFilter is the token kinds and modifiers a client reads.
type TokenFilter struct {
	kinds     uint32 // bit N for the TokenKind N
	modifiers TokenModifier
}

// NewTokenFilter makes a TokenFilter of the LSP names a client lists.
func NewTokenFilter(kinds, modifiers []string) TokenFilter {
	var f TokenFilter
	for i, name := range TokenKindNames {
		if slices.Contains(kinds, name) {
			f.kinds |= 1 << i
		}
	}
	for i, name := range TokenModifierNames {
		if slices.Contains(modifiers, name) {
			f.modifiers |= 1 << i
		}
	}
	return f
}

// Encode converts tokens — which must be sorted by Range.StartOffset, with
// each Token confined to a single line (see SemanticTokens) — into the LSP
// semanticTokens wire format: 5 uint32s per token (deltaLine,
// deltaStartChar, length, tokenType, tokenModifiers), per the
// textDocument/semanticTokens encoding in the LSP specification. Line and
// character are both relative to the previous token (or to the start of
// the document for the first token), and character is counted in UTF-16
// code units to match the LSP wire protocol's position encoding — text
// must be the exact content the offsets in tokens were computed against.
// A filter leaves out the kinds and modifiers outside it.
func Encode(text []byte, tokens []Token, filter ...TokenFilter) []uint32 {
	kinds, modifiers := ^uint32(0), ^TokenModifier(0)
	for _, f := range filter {
		kinds, modifiers = f.kinds, f.modifiers
	}
	data := make([]uint32, 0, len(tokens)*5)
	var prevLine, prevChar uint32
	var line, char uint32
	pos := 0

	for _, t := range tokens {
		if kinds&(1<<t.Kind) == 0 {
			continue
		}
		line, char, _ = advanceTo(text, pos, line, char, t.Range.StartOffset)
		length := utf16Length(text, t.Range.StartOffset, t.Range.EndOffset)

		deltaLine := line - prevLine
		deltaChar := char
		if deltaLine == 0 {
			deltaChar = char - prevChar
		}
		data = append(data, deltaLine, deltaChar, length, uint32(t.Kind), uint32(t.Modifiers&modifiers))
		prevLine, prevChar = line, char

		// Advance the cursor past the token itself without re-walking its
		// bytes: a Token never spans a line break (see SemanticTokens), so
		// its end column is simply its start column plus its UTF-16 length.
		pos = t.Range.EndOffset
		char += length
	}
	return data
}

// advanceTo walks text forward from byte offset pos (currently at line,
// char) to byte offset target, tracking line count and UTF-16 column along
// the way, and returns the updated (line, char, pos = target).
func advanceTo(text []byte, pos int, line, char uint32, target int) (uint32, uint32, int) {
	for pos < target {
		r, size := utf8.DecodeRune(text[pos:])
		pos += size
		if r == '\n' {
			line++
			char = 0
		} else {
			char += utf16Units(r)
		}
	}
	return line, char, pos
}

// utf16Length returns the UTF-16 length of text[start:end], which must not
// contain a line break (guaranteed for a Token by SemanticTokens).
func utf16Length(text []byte, start, end int) uint32 {
	var n uint32
	for i := start; i < end; {
		r, size := utf8.DecodeRune(text[i:])
		n += utf16Units(r)
		i += size
	}
	return n
}

// utf16Units returns how many UTF-16 code units r encodes as: 2 for runes
// outside the Basic Multilingual Plane (which need a surrogate pair), 1
// otherwise.
func utf16Units(r rune) uint32 {
	if r > 0xffff {
		return 2
	}
	return 1
}
