package langfeat

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/sivchari/golance/internal/check"
)

// HintKind names a category of inlay hint. The string values match the
// keys gopls's "hints" initializationOption setting uses, so an editor
// config already written for gopls enables the same kinds in golance
// without changes.
type HintKind string

// HintKind values, one per hint InlayHints can produce.
const (
	AssignVariableTypes    HintKind = "assignVariableTypes"
	ParameterNames         HintKind = "parameterNames"
	RangeVariableTypes     HintKind = "rangeVariableTypes"
	CompositeLiteralFields HintKind = "compositeLiteralFields"
	CompositeLiteralTypes  HintKind = "compositeLiteralTypes"
	ConstantValues         HintKind = "constantValues"
	FunctionTypeParameters HintKind = "functionTypeParameters"
)

// AllHintKinds lists every HintKind InlayHints can produce.
var AllHintKinds = []HintKind{
	AssignVariableTypes,
	ParameterNames,
	RangeVariableTypes,
	CompositeLiteralFields,
	CompositeLiteralTypes,
	ConstantValues,
	FunctionTypeParameters,
}

// RenderKind is how an LSP client should render a hint. It mirrors the two
// non-zero values of protocol.InlayHintKind without this package depending
// on go.lsp.dev/protocol — see doc.go.
type RenderKind int

// RenderKind values.
const (
	RenderNone      RenderKind = iota // no particular kind (e.g. a constant's value)
	RenderType                        // a type annotation
	RenderParameter                   // a parameter name
)

// Hint is one inlay hint: a label to render at Offset (a byte offset from
// the start of the file), plus the rendering metadata the server layer
// needs to build a protocol.InlayHint.
type Hint struct {
	Offset       int
	Label        string
	Kind         HintKind
	Render       RenderKind
	PaddingLeft  bool
	PaddingRight bool
	// Inserts is the text accepting the hint adds to the file. The hints of
	// one composite literal share it.
	Inserts []HintInsert
}

// HintInsert is text to add at Offset.
type HintInsert struct {
	Offset int
	Text   string
}

// ResolveHints expands a client's raw "hints" settings (keyed by the names
// in AllHintKinds, as in gopls's own setting) into a complete enabled-kind
// set. A kind is enabled unless raw explicitly sets it to false: a client
// that sends no settings at all, or omits a kind, gets every kind on by
// default (golance's more convenient out-of-the-box behavior compared to
// gopls, which defaults every kind off), while still letting an editor
// disable specific kinds one at a time.
func ResolveHints(raw map[string]bool) map[HintKind]bool {
	enabled := make(map[HintKind]bool, len(AllHintKinds))
	for _, k := range AllHintKinds {
		v, explicit := raw[string(k)]
		enabled[k] = !explicit || v
	}
	return enabled
}

// InlayHints returns every enabled inlay hint in file whose source range
// overlaps [startOffset, endOffset) (byte offsets from the start of the
// file), in source order.
func InlayHints(cp *check.CheckedPackage, file string, startOffset, endOffset int, enabled map[HintKind]bool) ([]Hint, error) {
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}
	info := cp.Info()
	q := fileQualifier(info, cp.Package(), astFile)

	var hints []Hint
	ast.Inspect(astFile, func(n ast.Node) bool {
		if n == nil || !overlapsRange(tf, n, startOffset, endOffset) {
			return false
		}
		hints = append(hints, hintsForNode(info, q, tf, n, enabled)...)
		return true
	})
	// A type missing for now is not worth a hint; the client asks again once
	// the package is checked in full.
	if cp.Partial() {
		hints = slices.DeleteFunc(hints, func(h Hint) bool { return MentionsUnknownType(h.Label) })
	}
	for i := range hints {
		hints[i].Label = shortLabel(hints[i].Label)
	}
	sort.SliceStable(hints, func(i, j int) bool { return hints[i].Offset < hints[j].Offset })
	return hints, nil
}

// maxLabelBytes is how much of a long label is kept, as in gopls.
const maxLabelBytes = 28

// shortLabel cuts a label too long to sit in a line of code.
func shortLabel(s string) string {
	const cut = "..."
	if len(s) <= maxLabelBytes+len(cut) {
		return s
	}
	end := maxLabelBytes
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + cut
}

// overlapsRange reports whether n's half-open source range [Pos, End)
// overlaps the half-open [start, end) requested. ast.Inspect returning
// false for a node whose range does not overlap prunes that whole subtree
// from the walk, the reason InlayHints can honor textDocument/inlayHint's
// Range without visiting a large file's entire AST.
func overlapsRange(tf *token.File, n ast.Node, start, end int) bool {
	return tf.Offset(n.Pos()) < end && tf.Offset(n.End()) > start
}

// hintsForNode returns the hints n itself contributes, for whichever of
// its enabled kinds apply to n's node type.
func hintsForNode(info *types.Info, q types.Qualifier, tf *token.File, n ast.Node, enabled map[HintKind]bool) []Hint {
	switch node := n.(type) {
	case *ast.AssignStmt:
		if enabled[AssignVariableTypes] && node.Tok == token.DEFINE {
			return variableTypeHints(info, q, tf, AssignVariableTypes, node.Lhs...)
		}
	case *ast.RangeStmt:
		if enabled[RangeVariableTypes] {
			return variableTypeHints(info, q, tf, RangeVariableTypes, node.Key, node.Value)
		}
	case *ast.CallExpr:
		return callExprHints(info, q, tf, node, enabled)
	case *ast.CompositeLit:
		return compositeLitHints(info, q, tf, node, enabled)
	case *ast.GenDecl:
		if enabled[ConstantValues] && node.Tok == token.CONST {
			return constantValueHints(info, tf, node)
		}
		if enabled[AssignVariableTypes] && node.Tok == token.VAR {
			return varDeclTypeHints(info, q, tf, node)
		}
	}
	return nil
}

// varDeclTypeHints returns a type hint for each name of decl, a var
// declaration, whose type is not written.
func varDeclTypeHints(info *types.Info, q types.Qualifier, tf *token.File, decl *ast.GenDecl) []Hint {
	var hints []Hint
	for _, spec := range decl.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok || vs.Type != nil {
			continue
		}
		for _, name := range vs.Names {
			hints = append(hints, variableTypeHints(info, q, tf, AssignVariableTypes, name)...)
		}
	}
	return hints
}

// variableTypeHints returns a hint of its type, tagged with kind, after each
// of exprs that has one.
func variableTypeHints(info *types.Info, q types.Qualifier, tf *token.File, kind HintKind, exprs ...ast.Expr) []Hint {
	var hints []Hint
	for _, e := range exprs {
		if e == nil {
			continue
		}
		t := info.TypeOf(e)
		if t == nil {
			continue
		}
		hints = append(hints, Hint{
			Offset:      tf.Offset(e.End()),
			Label:       types.TypeString(t, q),
			Kind:        kind,
			Render:      RenderType,
			PaddingLeft: true,
		})
	}
	return hints
}

// callExprHints returns call's enabled parameterNames and
// functionTypeParameters hints.
func callExprHints(info *types.Info, q types.Qualifier, tf *token.File, call *ast.CallExpr, enabled map[HintKind]bool) []Hint {
	var hints []Hint
	if enabled[ParameterNames] {
		hints = append(hints, parameterNameHints(info, tf, call)...)
	}
	if enabled[FunctionTypeParameters] {
		if h, ok := funcTypeParamHint(info, q, tf, call); ok {
			hints = append(hints, h)
		}
	}
	return hints
}

// parameterNameHints returns a "name:" hint before each of call's
// arguments whose corresponding parameter has a name, skipping an argument
// that is itself an identifier matching that parameter's name (redundant:
// gopls suppresses the same case). A variadic parameter's hint (on its
// first argument only) is labelled "name...:".
func parameterNameHints(info *types.Info, tf *token.File, call *ast.CallExpr) []Hint {
	t := info.TypeOf(call.Fun)
	if t == nil {
		return nil
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return nil
	}
	params := sig.Params()
	var hints []Hint
	for i, arg := range call.Args {
		if i > params.Len()-1 {
			break
		}
		param := params.At(i)
		if param.Name() == "" {
			continue
		}
		if id, ok := arg.(*ast.Ident); ok && id.Name == param.Name() {
			continue
		}
		label := param.Name()
		if sig.Variadic() && i == params.Len()-1 {
			label += ellipsis
		}
		hints = append(hints, Hint{
			Offset:       tf.Offset(arg.Pos()),
			Label:        label + ":",
			Kind:         ParameterNames,
			Render:       RenderParameter,
			PaddingRight: true,
		})
	}
	return hints
}

// funcTypeParamHint returns a hint of the type arguments of a generic call
// that are inferred rather than written: "[T, U]" after the function's name,
// or ", U" after those written.
func funcTypeParamHint(info *types.Info, q types.Qualifier, tf *token.File, call *ast.CallExpr) (Hint, bool) {
	fun, written := call.Fun, []ast.Expr(nil)
	switch f := call.Fun.(type) {
	case *ast.IndexExpr:
		fun, written = f.X, []ast.Expr{f.Index}
	case *ast.IndexListExpr:
		fun, written = f.X, f.Indices
	}
	id := calleeIdent(fun)
	if id == nil {
		return Hint{}, false
	}
	inst, ok := info.Instances[id]
	if !ok || inst.TypeArgs == nil || inst.TypeArgs.Len() <= len(written) {
		return Hint{}, false
	}
	args := make([]string, 0, inst.TypeArgs.Len()-len(written))
	for i := len(written); i < inst.TypeArgs.Len(); i++ {
		args = append(args, types.TypeString(inst.TypeArgs.At(i), q))
	}
	at, label := id.End(), "["+strings.Join(args, ", ")+"]"
	if len(written) > 0 {
		at, label = written[len(written)-1].End(), ", "+strings.Join(args, ", ")
	}
	return Hint{
		Offset: tf.Offset(at),
		Label:  label,
		Kind:   FunctionTypeParameters,
		Render: RenderType,
	}, true
}

// compositeLitHints returns lit's enabled compositeLiteralFields and
// compositeLiteralTypes hints.
func compositeLitHints(info *types.Info, q types.Qualifier, tf *token.File, lit *ast.CompositeLit, enabled map[HintKind]bool) []Hint {
	var hints []Hint
	if enabled[CompositeLiteralFields] {
		hints = append(hints, compositeLiteralFieldHints(info, tf, lit)...)
	}
	if enabled[CompositeLiteralTypes] {
		if h, ok := compositeLiteralTypeHint(info, q, tf, lit); ok {
			hints = append(hints, h)
		}
	}
	return hints
}

// compositeLiteralFieldHints returns a "fieldName:" hint before each
// unkeyed element of a struct composite literal, and before a key naming a
// promoted field the embedded fields that lead to it.
func compositeLiteralFieldHints(info *types.Info, tf *token.File, lit *ast.CompositeLit) []Hint {
	strct, ok := structOf(info.TypeOf(lit))
	if !ok {
		return nil
	}
	var hints []Hint
	for i, elt := range lit.Elts {
		var label string
		unkeyed := false
		if kv, keyed := elt.(*ast.KeyValueExpr); keyed {
			label = embeddedPath(info, strct, kv.Key)
		} else if i < strct.NumFields() {
			label, unkeyed = strct.Field(i).Name()+":", true
		}
		if label == "" {
			continue
		}
		hints = append(hints, Hint{
			Offset:       tf.Offset(elt.Pos()),
			Label:        label,
			Kind:         CompositeLiteralFields,
			Render:       RenderParameter,
			PaddingRight: unkeyed,
		})
	}
	// Keyed and unkeyed elements cannot be mixed, so accepting one hint
	// accepts them all.
	inserts := make([]HintInsert, len(hints))
	for i := range hints {
		inserts[i] = HintInsert{Offset: hints[i].Offset, Text: hints[i].Label}
	}
	for i := range hints {
		hints[i].Inserts = inserts
	}
	return hints
}

// embeddedPath returns "A.B." for a key naming a field promoted through the
// embedded fields A and B of strct, "" for any other.
func embeddedPath(info *types.Info, strct *types.Struct, key ast.Expr) string {
	id, ok := key.(*ast.Ident)
	if !ok {
		return ""
	}
	field := info.Uses[id]
	if field == nil {
		return ""
	}
	_, index, _ := types.LookupFieldOrMethod(strct, true, field.Pkg(), id.Name)
	var path strings.Builder
	for i := 0; i+1 < len(index); i++ {
		embedded := strct.Field(index[i])
		path.WriteString(embedded.Name())
		path.WriteByte('.')
		if strct, ok = structOf(embedded.Type()); !ok {
			return ""
		}
	}
	return path.String()
}

// structOf returns t's underlying *types.Struct, unwrapping a single level
// of pointer first (so &Point{...}'s literal still resolves).
func structOf(t types.Type) (*types.Struct, bool) {
	if t == nil {
		return nil, false
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	strct, ok := t.Underlying().(*types.Struct)
	return strct, ok
}

// compositeLiteralTypeHint returns a type-name hint at lit's opening brace,
// for a composite literal whose type is elided because it is implied by
// context (e.g. an element of a []Point or []*Point literal).
func compositeLiteralTypeHint(info *types.Info, q types.Qualifier, tf *token.File, lit *ast.CompositeLit) (Hint, bool) {
	if lit.Type != nil {
		return Hint{}, false
	}
	t := info.TypeOf(lit)
	if t == nil {
		return Hint{}, false
	}
	prefix := ""
	if p, ok := t.Underlying().(*types.Pointer); ok {
		prefix = "&"
		t = p.Elem()
	}
	return Hint{
		Offset: tf.Offset(lit.Lbrace),
		Label:  prefix + types.TypeString(t, q),
		Kind:   CompositeLiteralTypes,
		Render: RenderType,
	}, true
}

// constantValueHints returns a "= value[, value...]" hint after each spec
// in a const block whose constants' actual values are not already visible
// as literals in the source — most usefully, an iota-based spec.
func constantValueHints(info *types.Info, tf *token.File, decl *ast.GenDecl) []Hint {
	var hints []Hint
	for _, spec := range decl.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if h, ok := constantValueHint(info, tf, vs); ok {
			hints = append(hints, h)
		}
	}
	return hints
}

// constantValueHint returns vs's "= value[, value...]" hint, if any of its
// names' values are not already visible as literals in vs.Values.
func constantValueHint(info *types.Info, tf *token.File, vs *ast.ValueSpec) (Hint, bool) {
	showHint := len(vs.Values) == 0
	checkValues := len(vs.Names) == len(vs.Values)

	var values []string
	for i, name := range vs.Names {
		obj, ok := info.ObjectOf(name).(*types.Const)
		if !ok || obj.Val().Kind() == constant.Unknown {
			continue
		}
		if checkValues {
			if _, bad := vs.Values[i].(*ast.BadExpr); bad {
				continue
			}
			if !alreadyLiteral(vs.Values[i], obj.Val()) {
				showHint = true
			}
		}
		values = append(values, obj.Val().String())
	}
	if !showHint || len(values) == 0 {
		return Hint{}, false
	}
	return Hint{
		Offset:      tf.Offset(vs.End()),
		Label:       "= " + strings.Join(values, ", "),
		Kind:        ConstantValues,
		Render:      RenderNone,
		PaddingLeft: true,
	}, true
}

// alreadyLiteral reports whether value's source expression is a basic
// literal (or a boolean, whose "true"/"false" spelling is already its
// value) — the cases where printing the resolved value would just repeat
// what the source already shows.
func alreadyLiteral(expr ast.Expr, value constant.Value) bool {
	if _, ok := expr.(*ast.BasicLit); ok {
		return true
	}
	return value.Kind() == constant.Bool
}
