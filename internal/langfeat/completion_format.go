package langfeat

import (
	"bytes"
	"fmt"
	"go/types"
	"strconv"
	"strings"
)

// ellipsis spreads a slice into variadic parameters.
const ellipsis = "..."

// labelDetail describes a statement label, and elidedStruct a struct whose
// fields are left out.
const (
	labelDetail  = "label"
	elidedStruct = "struct{...}"
)

// list ranks the collected candidates and formats those that are returned.
// Formatting happens only here: rendering types is too costly to do for
// every candidate of a large package.
func (c *completer) list() *CompletionList {
	out := &CompletionList{
		Insert:     Range{StartOffset: c.identStart, EndOffset: max(c.identStart, c.offset)},
		Replace:    Range{StartOffset: c.identStart, EndOffset: c.identEnd},
		Unimported: c.unimported,
	}
	candidates := c.finish()
	out.IsIncomplete = c.incomplete
	out.Items = make([]CompletionItem, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for i := range candidates {
		item := c.format(&candidates[i])
		if seen[item.Label] {
			continue
		}
		seen[item.Label] = true
		item.SortText = fmt.Sprintf("%s%05d", rankInScope, len(out.Items))
		item.Score = candidates[i].score
		// Preselecting is only worth overriding a client's memory of past
		// choices when the type says the candidate is wanted.
		item.Preselect = len(out.Items) == 0 && candidates[i].typed
		out.Items = append(out.Items, item)
	}
	return out
}

func (c *completer) format(cand *candidate) CompletionItem {
	item := CompletionItem{
		Label:               cand.label,
		Kind:                cand.kind,
		Detail:              cand.detail,
		InsertText:          cand.insert,
		Snippet:             cand.snippet,
		FilterText:          cand.filter,
		Deprecated:          cand.deprecated,
		AdditionalTextEdits: cand.edits,
	}
	if cand.obj == nil {
		return item
	}
	if item.Detail == "" {
		item.Detail = c.detail(cand)
		if cand.from != "" && cand.kind != KindPackage {
			item.Detail = strings.TrimPrefix(item.Detail+" (from "+strconv.Quote(cand.from)+")", " ")
		}
	}
	text := c.writeUse(cand, &item)
	before, after := c.wrapping(cand, &item)
	if before != "" {
		// Behind a selector the operator goes before its base.
		if start, ok := c.selectorStart(); ok && cand.member {
			item.AdditionalTextEdits = append(item.AdditionalTextEdits, Edit{Range: Range{StartOffset: start, EndOffset: start}, NewText: before})
			before = ""
		}
	}
	if full := before + text + after; full != cand.label {
		item.InsertText = full
		if item.FilterText == "" {
			item.FilterText = cand.label
		}
	}
	return item
}

// detail describes cand as gopls does: the type of its object rather than
// its declaration, the signature of a call without type parameters, and only
// the shape of a struct or an interface.
func (c *completer) detail(cand *candidate) string {
	obj := cand.obj
	if _, ok := obj.(*types.Builtin); ok {
		return builtinDetail(obj.Name())
	}
	if obj.Parent() == types.Universe {
		return ""
	}
	switch o := obj.(type) {
	case *types.PkgName:
		return strconv.Quote(o.Imported().Path())
	case *types.Label:
		return labelDetail
	case *types.TypeName:
		switch u := o.Type().Underlying().(type) {
		case *types.Struct:
			return elidedStruct
		case *types.Interface:
			return "interface{...}"
		default:
			return types.TypeString(u, c.qualifier)
		}
	case *types.Var:
		if _, ok := o.Type().(*types.Struct); ok {
			return elidedStruct
		}
	}
	t := obj.Type()
	if sig, ok := t.Underlying().(*types.Signature); ok && cand.fit.call {
		t = types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
	}
	return strings.TrimPrefix(types.TypeString(t, c.qualifier), "untyped ")
}

// writeUse returns the text that uses cand: its name, with a call or type
// arguments where those are wanted.
func (c *completer) writeUse(cand *candidate, item *CompletionItem) string {
	text := cand.label
	if cand.fit.call && c.opts.Snippets && !c.followedByParen() {
		text, item.Snippet = c.callSnippet(cand, text), true
	}
	if c.exp.wantType && c.opts.Snippets && isGenericType(cand.obj) && !c.followedByBracket() {
		text, item.Snippet = escapeSnippet(text)+"[${1:}]", true
	}
	for _, op := range cand.fit.suffix {
		switch {
		case op == opSlice:
			text += "[:]"
		case c.opts.Snippets:
			// Which element is for the user to fill in.
			if !item.Snippet {
				text, item.Snippet = escapeSnippet(text), true
			}
			text += "[${" + strconv.Itoa(strings.Count(text, "${")+1) + ":}]"
		}
	}
	if cand.fit.spread {
		text += ellipsis
	}
	return text
}

// wrapping returns what goes around cand's use: a conversion, adding the
// imports it needs to item, and an operator.
func (c *completer) wrapping(cand *candidate, item *CompletionItem) (before, after string) {
	if cand.fit.conv != nil {
		if s, edits, ok := c.typeString(cand.fit.conv); ok {
			before, after = s+"(", ")"
			item.AdditionalTextEdits = append(edits, item.AdditionalTextEdits...)
		}
	}
	op := cand.fit.prefix
	if op != "" && c.exp.literalHead {
		op = "&"
	}
	return before + op, after
}

// selectorStart returns where the selector around the cursor begins.
func (c *completer) selectorStart() (int, bool) {
	if c.view == nil {
		return 0, false
	}
	sel, ok := selectorOf(c.view.path)
	if !ok {
		return 0, false
	}
	start, _, ok := c.view.origSpan(sel.X)
	return start, ok
}

func (c *completer) nextByte() byte {
	rest := bytes.TrimLeft(c.text[c.identEnd:], " \t")
	if len(rest) == 0 {
		return 0
	}
	return rest[0]
}

func (c *completer) followedByParen() bool { return c.nextByte() == '(' }

func (c *completer) followedByBracket() bool { return c.nextByte() == '[' }

func isGenericType(obj types.Object) bool {
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return false
	}
	named, ok := types.Unalias(tn.Type()).(*types.Named)
	return ok && named.TypeParams().Len() > 0 && named.TypeArgs().Len() == 0
}

// callSnippet writes the call of cand, whose name is name.
func (c *completer) callSnippet(cand *candidate, name string) string {
	if _, ok := cand.obj.(*types.Builtin); ok {
		params := []string{""}
		if cand.obj.Name() == builtinRecover {
			params = nil
		}
		return writeCall(name, nil, params, false)
	}
	sig, ok := cand.obj.Type().Underlying().(*types.Signature)
	if !ok {
		return escapeSnippet(name)
	}
	var typeArgs []string
	if !c.followedByBracket() {
		typeArgs = c.explicitTypeArgs(sig)
	}
	params := make([]string, sig.Params().Len())
	if c.opts.Placeholders {
		for i := range params {
			params[i] = c.paramString(sig, i)
		}
	}
	return writeCall(name, typeArgs, params, c.opts.Placeholders)
}

// writeCall returns the snippet calling name with the given type arguments
// and parameters, the way gopls writes it: a placeholder for each of them, or
// else one empty tab stop between the brackets that need filling.
func writeCall(name string, typeArgs, params []string, placeholders bool) string {
	var b strings.Builder
	b.WriteString(escapeSnippet(name))
	stop := 0
	list := func(opening byte, items []string, closing byte) {
		if !placeholders && len(items) > 0 {
			items = []string{""}
		}
		b.WriteByte(opening)
		for i, item := range items {
			if i > 0 {
				b.WriteString(", ")
			}
			stop++
			b.WriteString("${" + strconv.Itoa(stop) + ":" + escapeSnippet(item) + "}")
		}
		b.WriteByte(closing)
	}
	if len(typeArgs) > 0 {
		list('[', typeArgs, ']')
	}
	list('(', params, ')')
	return b.String()
}

// stop returns tab stop n, holding text only if the client asked for
// placeholders.
func (c *completer) stop(n int, text string) string {
	if !c.opts.Placeholders {
		text = ""
	}
	return "${" + strconv.Itoa(n) + ":" + text + "}"
}

func (c *completer) paramString(sig *types.Signature, i int) string {
	p := sig.Params().At(i)
	t := p.Type()
	dots := ""
	if sig.Variadic() && i == sig.Params().Len()-1 {
		if slice, ok := t.(*types.Slice); ok {
			t, dots = slice.Elem(), ellipsis
		}
	}
	s := dots + types.TypeString(t, c.qualifier)
	if p.Name() != "" {
		s = p.Name() + " " + s
	}
	return s
}

// explicitTypeArgs returns sig's type parameter names if some of them cannot
// be inferred from arguments and so must be written out.
func (c *completer) explicitTypeArgs(sig *types.Signature) []string {
	tparams := sig.TypeParams()
	if tparams.Len() == 0 {
		return nil
	}
	params := make([]*types.TypeParam, 0, tparams.Len())
	for tp := range tparams.TypeParams() {
		params = append(params, tp)
	}
	u := newUnifier(params)
	for v := range sig.Params().Variables() {
		u.unify(v.Type(), v.Type())
	}
	last := 0
	for i, tp := range params {
		if u.bound[tp] == nil {
			last = i + 1
		}
	}
	names := make([]string, last)
	for i := range last {
		names[i] = params[i].Obj().Name()
	}
	return names
}

// snippetEscaper escapes the characters LSP snippet syntax interprets.
var snippetEscaper = strings.NewReplacer(`\`, `\\`, `$`, `\$`, `}`, `\}`)

func escapeSnippet(s string) string { return snippetEscaper.Replace(s) }

// isDeprecated reports whether obj's documentation marks it deprecated.
func (c *completer) isDeprecated(obj types.Object) bool {
	switch {
	case obj.Pkg() == nil:
		return false
	case obj.Pkg() != c.pkg:
		return c.opts.Deprecated != nil && c.opts.Deprecated(obj)
	}
	if c.deprecated == nil {
		c.deprecated = deprecatedPositions(c.cp.Files())
	}
	return c.deprecated[obj.Pos()]
}
