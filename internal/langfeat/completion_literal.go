package langfeat

import (
	"go/types"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// literalTarget returns the type a literal at the cursor would have, and
// whether "&" must be written before it.
func (c *completer) literalTarget() (t types.Type, address, ok bool) {
	e := &c.exp
	if e.wantType || !e.hasType() || len(e.free) > 0 {
		return nil, false, false
	}
	t = e.typ
	referenced := false
	for _, mod := range e.mods {
		if mod != modReference {
			return nil, false, false
		}
		referenced = true
	}
	if ptr, isPtr := t.Underlying().(*types.Pointer); isPtr {
		return ptr.Elem(), !referenced, true
	}
	return t, false, !referenced
}

// collectLiterals adds the literals that make a value of the expected type:
// composite literals, make calls and function literals.
func (c *completer) collectLiterals() {
	t, address, ok := c.literalTarget()
	if !ok || types.IsInterface(t) {
		return
	}
	if _, isParam := types.Unalias(t).(*types.TypeParam); isParam {
		return
	}
	name, edits, ok := c.typeString(t)
	if !ok {
		return
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		c.addConversionLiteral(t, name, edits, address)
	case *types.Struct:
		c.addCompositeLiteral(t, name, edits, address)
	case *types.Array, *types.Slice, *types.Map:
		c.addCompositeLiteral(t, name, edits, address)
		if _, isArray := u.(*types.Array); !isArray && !address {
			c.addMake(t, name, edits)
		}
	case *types.Chan:
		if !address {
			c.addMake(t, name, edits)
		}
	case *types.Signature:
		if !address {
			c.addFuncLiteral(u)
		}
	}
}

// literalMatch rates a literal of t, written name, against the typed text:
// the user may type the whole type, its base name or its element type.
func (c *completer) literalMatch(t types.Type, name string) (filter string, score float64) {
	filter = name
	switch u := types.Unalias(t).(type) {
	case *types.Named:
		filter = u.Obj().Name()
	case *types.Slice:
		filter = strings.TrimPrefix(name, "[]")
	}
	score = c.match(filter)
	if score == 0 {
		filter, score = name, c.match(name)
	}
	return filter, score
}

func (c *completer) addCompositeLiteral(t types.Type, name string, edits []Edit, address bool) {
	filter, match := c.literalMatch(t, name)
	if match == 0 {
		return
	}
	if address {
		name = "&" + name
	}
	cand := candidate{
		label:  name + "{}",
		kind:   KindVar,
		score:  literalScore * match,
		typed:  true,
		edits:  edits,
		filter: filter,
	}
	if c.opts.Snippets {
		cand.insert, cand.snippet = escapeSnippet(name)+"{${1:}}", true
	}
	c.candidates = append(c.candidates, cand)
}

// addConversionLiteral offers "name()", a conversion to the basic type
// expected. Neither an untyped one nor the address of one can be written.
func (c *completer) addConversionLiteral(t types.Type, name string, edits []Edit, address bool) {
	match := c.match(name)
	if match == 0 || address || isUntypedType(t) {
		return
	}
	cand := candidate{label: name + "()", kind: KindVar, detail: types.TypeString(t, nil), score: literalScore * match, typed: true, edits: edits, filter: name}
	if c.opts.Snippets {
		cand.insert, cand.snippet = escapeSnippet(name)+"(${1:})", true
	}
	c.candidates = append(c.candidates, cand)
}

func (c *completer) addMake(t types.Type, name string, edits []Edit) {
	// Typing the type, or the element of a slice, finds its make too.
	typed := builtinMake + "." + strings.TrimPrefix(name, "[]")
	match := c.match(typed)
	if match == 0 {
		return
	}
	filter := builtinMake
	if c.match(filter) == 0 {
		filter = typed
	}
	cand := candidate{kind: KindFunc, score: literalScore * 0.99 * match, typed: true, edits: edits, filter: filter}
	if _, ok := t.Underlying().(*types.Slice); ok {
		cand.label = "make(" + name + ", 0)"
		if c.opts.Snippets {
			cand.insert, cand.snippet = "make("+escapeSnippet(name)+", "+c.stop(1, "0")+")", true
		}
	} else {
		cand.label = "make(" + name + ")"
	}
	c.candidates = append(c.candidates, cand)
}

func (c *completer) addFuncLiteral(sig *types.Signature) {
	match := c.match("func")
	if match == 0 {
		return
	}
	text, edits, ok := c.funcLiteralHead(sig)
	if !ok {
		return
	}
	cand := candidate{label: text + " {}", kind: KindVar, score: literalScore * match, typed: true, edits: edits, filter: "func"}
	if c.opts.Snippets {
		cand.insert, cand.snippet = escapeSnippet(text)+" {${1:}}", true
	}
	c.candidates = append(c.candidates, cand)
}

// funcLiteralHead writes "func(params) results" for a literal of signature
// sig, naming the parameters that have none.
func (c *completer) funcLiteralHead(sig *types.Signature) (head string, edits []Edit, ok bool) {
	write := func(t types.Type) (string, bool) {
		s, more, ok := c.typeString(t)
		for _, edit := range more {
			if !slices.Contains(edits, edit) {
				edits = append(edits, edit)
			}
		}
		return s, ok
	}
	params, ok := literalParams(sig, write)
	if !ok {
		return "", nil, false
	}
	results, ok := literalResults(sig, write)
	if !ok {
		return "", nil, false
	}
	return "func(" + params + ")" + results, edits, true
}

// literalParams writes sig's parameters, using write for their types.
func literalParams(sig *types.Signature, write func(types.Type) (string, bool)) (string, bool) {
	params := make([]string, 0, sig.Params().Len())
	used := map[string]int{}
	for i := range sig.Params().Len() {
		p := sig.Params().At(i)
		typ, dots := p.Type(), ""
		if slice, isSlice := typ.(*types.Slice); isSlice && sig.Variadic() && i == sig.Params().Len()-1 {
			typ, dots = slice.Elem(), ellipsis
		}
		s, ok := write(typ)
		if !ok {
			return "", false
		}
		name := p.Name()
		if name == "" || name == "_" {
			name = shortName(typ)
		}
		params = append(params, numbered(used, name)+" "+dots+s)
	}
	return strings.Join(params, ", "), true
}

// literalResults writes sig's results, with the space before them.
func literalResults(sig *types.Signature, write func(types.Type) (string, bool)) (string, bool) {
	results := make([]string, 0, sig.Results().Len())
	named := false
	for v := range sig.Results().Variables() {
		s, ok := write(v.Type())
		if !ok {
			return "", false
		}
		if v.Name() != "" {
			s, named = v.Name()+" "+s, true
		}
		results = append(results, s)
	}
	switch {
	case len(results) == 0:
		return "", true
	case len(results) == 1 && !named:
		return " " + results[0], true
	}
	return " (" + strings.Join(results, ", ") + ")", true
}

// numbered returns name, with a number appended if used already holds it.
func numbered(used map[string]int, name string) string {
	used[name]++
	if n := used[name]; n > 1 {
		return name + strconv.Itoa(n)
	}
	return name
}

// shortName proposes a variable name for a value of type t: the initial of
// its type name, the conventional Go choice.
func shortName(t types.Type) string {
	for {
		switch u := types.Unalias(t).(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		case *types.Named:
			switch {
			case u.Obj().Name() == "Context":
				return "ctx"
			case u.Obj().Name() == errorName:
				return errVarName
			}
			r, _ := utf8.DecodeRuneInString(u.Obj().Name())
			return string(unicode.ToLower(r))
		case *types.Basic:
			r, _ := utf8.DecodeRuneInString(u.Name())
			return string(unicode.ToLower(r))
		default:
			return "v"
		}
	}
}

// collectTypeLiteralNames adds, where an interface is expected, literals of
// the package's struct types implementing it.
func (c *completer) collectTypeLiteralNames() {
	scope := c.pkg.Scope()
	for _, name := range scope.Names() {
		if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
			c.addImplementingLiteral(tn, "", nil)
		}
	}
}

// implementingOperator returns what to write before a literal of named for it
// to implement iface, and reports whether anything does.
func implementingOperator(named *types.Named, iface *types.Interface) (op string, ok bool) {
	switch {
	case types.Implements(named, iface):
		return "", true
	case types.Implements(types.NewPointer(named), iface):
		return "&", true
	}
	return "", false
}

// addImplementingLiteral adds a literal of the struct type tn, written after
// qualifier, if an interface is expected that it implements. edits import
// its package.
func (c *completer) addImplementingLiteral(tn *types.TypeName, qualifier string, edits []Edit) {
	t, referenced, ok := c.literalTarget()
	if !ok || referenced || c.testOnly(tn) {
		return
	}
	iface, ok := t.Underlying().(*types.Interface)
	if !ok || iface.Empty() {
		return
	}
	named, ok := types.Unalias(tn.Type()).(*types.Named)
	if !ok || named.TypeParams().Len() > 0 {
		return
	}
	if _, ok := named.Underlying().(*types.Struct); !ok {
		return
	}
	name := qualifier + tn.Name()
	match := c.match(name)
	if match == 0 {
		return
	}
	amp, ok := implementingOperator(named, iface)
	if !ok {
		return
	}
	// Behind a selector the operator goes before its base.
	if start, ok := c.selectorStart(); ok && qualifier == "" && amp != "" {
		edits = append(slices.Clip(edits), Edit{Range: Range{StartOffset: start, EndOffset: start}, NewText: amp})
		amp = ""
	}
	cand := candidate{label: amp + name + "{}", kind: KindVar, score: literalScore * match, typed: true, filter: name, edits: edits}
	if c.opts.Snippets {
		cand.insert, cand.snippet = amp+name+"{${1:}}", true
	}
	c.candidates = append(c.candidates, cand)
}
