package tmplfeat

import (
	"bytes"
	"cmp"
	"slices"
	"strings"
	"text/template/parse"
)

// Kind is what a symbol of a template is.
type Kind uint8

// The symbol kinds.
const (
	KindField Kind = iota + 1
	KindVariable
	KindFunction
	KindTemplate
	KindTemplateDef
	KindNil
	KindBool
	KindNumber
	KindString
)

// Symbol is one name or literal of a template.
type Symbol struct {
	Range Range
	// Name is empty for a literal. A field's has no leading dot.
	Name string
	Kind Kind
	// Def marks a variable or template definition.
	Def bool
}

// Symbols returns the file's symbols in order, none if it does not parse.
func (f *File) Symbols() []Symbol { return f.symbols }

// SymbolAt returns the symbol at offset.
func (f *File) SymbolAt(offset int) (Symbol, bool) {
	for _, s := range f.symbols {
		if s.Range.Start <= offset && offset <= s.Range.End {
			return s, true
		}
	}
	return Symbol{}, false
}

// sortSymbols orders symbols by position, definitions first.
func sortSymbols(symbols []Symbol) []Symbol {
	slices.SortStableFunc(symbols, func(a, b Symbol) int {
		def := func(s Symbol) int {
			if s.Def {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Range.Start, b.Range.Start), cmp.Compare(def(a), def(b)), cmp.Compare(a.Kind, b.Kind))
	})
	return slices.Compact(symbols)
}

// walker collects the symbols of parse trees.
type walker struct {
	src     []byte
	symbols []Symbol
}

func (w *walker) add(r Range, name string, kind Kind, def bool) {
	if r.Start >= 0 && r.End <= len(w.src) {
		w.symbols = append(w.symbols, Symbol{Range: r, Name: name, Kind: kind, Def: def})
	}
}

// literal adds an unnamed symbol of length n at pos.
func (w *walker) literal(pos parse.Pos, n int, name string, kind Kind) {
	w.add(Range{Start: int(pos), End: int(pos) + n}, name, kind, false)
}

// chain adds a symbol per element of idents, written joined by dots around
// pos; prefix is "." for fields. The parser's position may be that of a later
// element.
func (w *walker) chain(pos parse.Pos, prefix string, idents []string, def bool) {
	written := []byte(prefix + strings.Join(idents, "."))
	at := bytes.LastIndex(w.src[:min(int(pos)+len(written), len(w.src))], written)
	if at < 0 {
		return
	}
	at += len(prefix)
	for _, ident := range idents {
		kind := KindField
		if strings.HasPrefix(ident, "$") {
			kind = KindVariable
		}
		w.add(Range{Start: at, End: at + len(ident)}, ident, kind, def && kind == KindVariable)
		at += len(ident) + 1
	}
}

// walk visits node. def marks the variables a pipeline declares.
func (w *walker) walk(node parse.Node, def bool) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, child := range n.Nodes {
			w.walk(child, false)
		}
	case *parse.ActionNode:
		w.pipe(n.Pipe)
	case *parse.IfNode:
		w.branch(&n.BranchNode)
	case *parse.RangeNode:
		w.branch(&n.BranchNode)
	case *parse.WithNode:
		w.branch(&n.BranchNode)
	case *parse.TemplateNode:
		// Pos is that of the opening quote of the name.
		w.add(Range{Start: int(n.Pos) + 1, End: int(n.Pos) + 1 + len(n.Name)}, n.Name, KindTemplate, false)
		w.pipe(n.Pipe)
	case *parse.CommandNode:
		for _, arg := range n.Args {
			w.walk(arg, false)
		}
	case *parse.PipeNode:
		w.pipe(n)
	default:
		w.operand(node, def)
	}
}

// operand visits a leaf or field chain.
func (w *walker) operand(node parse.Node, def bool) {
	switch n := node.(type) {
	case *parse.FieldNode:
		w.chain(n.Pos, ".", n.Ident, false)
	case *parse.VariableNode:
		w.chain(n.Pos, "", n.Ident, def)
	case *parse.ChainNode:
		w.walk(n.Node, false)
		w.chain(n.Pos, ".", n.Field, false)
	case *parse.IdentifierNode:
		w.literal(n.Pos, len(n.Ident), n.Ident, KindFunction)
	case *parse.DotNode:
		w.literal(n.Pos, 1, "dot", KindVariable)
	case *parse.NilNode:
		w.literal(n.Pos, len("nil"), "nil", KindNil)
	case *parse.BoolNode:
		length := len("false")
		if n.True {
			length = len("true")
		}
		w.literal(n.Pos, length, "", KindBool)
	case *parse.NumberNode:
		w.literal(n.Pos, len(n.Text), "", KindNumber)
	case *parse.StringNode:
		w.literal(n.Pos, len(n.Quoted), "", KindString)
	}
}

func (w *walker) pipe(p *parse.PipeNode) {
	if p == nil {
		return
	}
	for _, decl := range p.Decl {
		w.walk(decl, true)
	}
	for _, cmd := range p.Cmds {
		w.walk(cmd, false)
	}
}

func (w *walker) branch(b *parse.BranchNode) {
	w.pipe(b.Pipe)
	w.walk(b.List, false)
	w.walk(b.ElseList, false)
}
