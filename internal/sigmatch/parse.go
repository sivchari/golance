package sigmatch

import (
	"strconv"
	"strings"
)

// delimiters end a name in a canonical signature.
const delimiters = "()[]{},;| \""

// unary are the prefixes of the types built from one other type. "[]" is
// among them so that it is not read as an array length.
var unary = []string{"*", "...", "[]", "<-chan ", "chan<- ", "chan "}

// parser reads a canonical signature. ok turns false at the first thing it
// cannot read.
type parser struct {
	s  string
	ok bool
}

// parse returns the tree of the canonical signature text.
func parse(text string) (*node, bool) {
	p := &parser{s: text, ok: true}
	n := p.signature()
	return n, p.ok && p.s == ""
}

func leaf(head string, kids ...*node) *node { return &node{head: head, kids: kids, param: -1} }

// eat consumes prefix, if the rest starts with it.
func (p *parser) eat(prefix string) bool {
	rest, found := strings.CutPrefix(p.s, prefix)
	p.s = rest
	return found
}

func (p *parser) expect(prefix string) {
	if !p.eat(prefix) {
		p.fail()
	}
}

func (p *parser) fail() {
	p.ok = false
	p.s = ""
}

// word consumes the text up to the next delimiter.
func (p *parser) word() string {
	i := strings.IndexAny(p.s, delimiters)
	if i < 0 {
		i = len(p.s)
	}
	w := p.s[:i]
	p.s = p.s[i:]
	return w
}

// signature reads "(params)(results)".
func (p *parser) signature() *node {
	params := p.tuple("(", ")")
	return leaf("sig", params, p.tuple("(", ")"))
}

// tuple reads a comma separated list of types between open and end.
func (p *parser) tuple(open, end string) *node {
	p.expect(open)
	n := leaf(open)
	for p.ok && !p.eat(end) {
		n.kids = append(n.kids, p.typ())
		if !p.eat(",") {
			p.expect(end)
			break
		}
	}
	return n
}

func (p *parser) typ() *node {
	for _, prefix := range unary {
		if p.eat(prefix) {
			return leaf(strings.TrimSpace(prefix), p.typ())
		}
	}
	switch {
	case p.eat("["):
		length, rest, found := strings.Cut(p.s, "]")
		if !found {
			p.fail()
			return leaf("")
		}
		p.s = rest
		return leaf("["+length+"]", p.typ())
	case p.eat("map["):
		key := p.typ()
		p.expect("]")
		return leaf("map", key, p.typ())
	case strings.HasPrefix(p.s, "func("):
		p.s = p.s[len("func"):]
		return leaf("func", p.signature())
	case p.eat("struct{"):
		return p.body("struct")
	case p.eat("interface{"):
		return p.body("interface")
	case p.eat(string(paramMark)):
		return p.param()
	}
	name := p.word()
	switch {
	case name == "":
		p.fail()
		return leaf("")
	case strings.HasPrefix(p.s, "["):
		n := p.tuple("[", "]")
		n.head = name
		return n
	}
	return leaf(name)
}

// param reads the index of a type parameter.
func (p *parser) param() *node {
	i := 0
	for i < len(p.s) && p.s[i] >= '0' && p.s[i] <= '9' {
		i++
	}
	index, err := strconv.Atoi(p.s[:i])
	if err != nil {
		p.fail()
		return leaf("")
	}
	p.s = p.s[i:]
	return &node{param: index}
}

// body reads the members of a struct or interface literal: names, separators
// and tags as they are written, and the types and signatures among them.
func (p *parser) body(kind string) *node {
	n := leaf(kind)
	for p.ok && !p.eat("}") {
		switch {
		case p.s == "":
			p.fail()
		case strings.ContainsRune(";| ", rune(p.s[0])):
			n.kids = append(n.kids, leaf(p.s[:1]))
			p.s = p.s[1:]
		case p.s[0] == '"':
			n.kids = append(n.kids, leaf(p.quoted()))
		case p.s[0] == '(':
			n.kids = append(n.kids, p.signature())
		default:
			n.kids = append(n.kids, p.typ())
		}
	}
	return n
}

func (p *parser) quoted() string {
	q, err := strconv.QuotedPrefix(p.s)
	if err != nil {
		p.fail()
		return ""
	}
	p.s = p.s[len(q):]
	return q
}
