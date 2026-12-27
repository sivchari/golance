package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"
	"unicode/utf8"
)

// formatOperand is one part of a format string that consumes a call
// argument: a verb, or a "*" width or precision.
type formatOperand struct {
	start, end token.Pos
	arg        int // index into the call's arguments
}

// formatOperands parses the format string literal lit and returns the
// argument each of its operands consumes, first being the argument index of
// the first variadic argument. It returns nil for a malformed format.
//
// A directive without "*" spans from its "%" through the verb; with "*",
// each "*" and the verb are reported separately so their ranges stay
// disjoint.
func formatOperands(lit *ast.BasicLit, first int) []formatOperand {
	format, offsets, ok := decodeStringLit(lit.Value)
	if !ok {
		return nil
	}
	p := formatParser{format: format, first: first, next: first}
	for p.pos < len(format) {
		if format[p.pos] != '%' {
			p.pos++
			continue
		}
		if !p.directive() {
			return nil
		}
	}
	out := make([]formatOperand, len(p.operands))
	for i, op := range p.operands {
		out[i] = formatOperand{
			start: lit.Pos() + token.Pos(offsets[op.from]),
			end:   lit.Pos() + token.Pos(offsets[op.to]),
			arg:   op.arg,
		}
	}
	return out
}

// formatDirectives returns where the directives of the format string literal
// lit are, "%%" aside, first being as for formatOperands. ok is false for a
// malformed format.
func formatDirectives(lit *ast.BasicLit, first int) (directives []formatOperand, ok bool) {
	format, offsets, ok := decodeStringLit(lit.Value)
	if !ok {
		return nil, false
	}
	p := formatParser{format: format, first: first, next: first}
	for p.pos < len(format) {
		if format[p.pos] != '%' {
			p.pos++
			continue
		}
		from := p.pos
		if !p.directive() {
			return nil, false
		}
		if format[p.pos-1] != '%' {
			directives = append(directives, formatOperand{
				start: lit.Pos() + token.Pos(offsets[from]),
				end:   lit.Pos() + token.Pos(offsets[p.pos]),
			})
		}
	}
	return directives, true
}

// formatLiteral returns the format string literal of a call that looks like
// printf's, to a variadic function whose last fixed parameter is given as a
// string literal, and the index of the first argument it formats.
func formatLiteral(info *types.Info, call *ast.CallExpr) (lit *ast.BasicLit, first int, ok bool) {
	sig, ok := info.TypeOf(call.Fun).(*types.Signature)
	if !ok || !sig.Variadic() {
		return nil, 0, false
	}
	idx := sig.Params().Len() - 2
	if idx < 0 || idx >= len(call.Args) {
		return nil, 0, false
	}
	lit, ok = call.Args[idx].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return nil, 0, false
	}
	return lit, idx + 1, true
}

// decodeStringLit unquotes a string literal and returns, for every byte
// offset of the result plus one past the end, the offset in src it came
// from.
func decodeStringLit(src string) (value string, offsets []int, ok bool) {
	if len(src) < 2 {
		return "", nil, false
	}
	quote := src[0]
	body := src[1 : len(src)-1]
	var b strings.Builder
	at := 1
	for body != "" {
		if quote == '`' {
			if body[0] != '\r' {
				b.WriteByte(body[0])
				offsets = append(offsets, at)
			}
			body = body[1:]
			at++
			continue
		}
		r, multibyte, tail, err := strconv.UnquoteChar(body, quote)
		if err != nil {
			return "", nil, false
		}
		n := 1
		if r >= utf8.RuneSelf && multibyte {
			n = utf8.RuneLen(r)
			b.WriteRune(r)
		} else {
			b.WriteByte(byte(r)) //nolint:gosec // UnquoteChar yields a byte value unless multibyte
		}
		for range n {
			offsets = append(offsets, at)
		}
		at += len(body) - len(tail)
		body = tail
	}
	offsets = append(offsets, at)
	return b.String(), offsets, true
}

type pendingOperand struct{ from, to, arg int }

// formatParser walks one format string's directives in order.
type formatParser struct {
	format      string
	pos         int
	first, next int // first variadic argument, and the next one to consume
	operands    []pendingOperand
}

// directive parses the directive starting at p.pos, which holds "%".
func (p *formatParser) directive() bool {
	start := p.pos
	p.pos++
	p.skip("#0+- ")

	index, ok := p.index()
	if !ok {
		return false
	}
	index, starred := p.width(index)
	if p.peek() == '.' {
		var precisionStar bool
		if index, precisionStar, ok = p.precision(index); !ok {
			return false
		}
		starred = starred || precisionStar
	}

	if index < 0 {
		if index, ok = p.index(); !ok {
			return false
		}
	}
	if p.pos >= len(p.format) {
		return false
	}
	verbAt := p.pos
	verb, size := utf8.DecodeRuneInString(p.format[p.pos:])
	p.pos += size
	if verb == '%' {
		return true
	}
	switch {
	case starred && index >= 0:
		p.consume(index, p.pos)
	case starred:
		p.consume(verbAt, p.pos)
	default:
		p.consume(start, p.pos)
	}
	return true
}

// width parses a width, which "*" takes from the arguments; index is the
// explicit argument index just parsed, or -1. It returns the index still
// unconsumed and whether there was a "*".
func (p *formatParser) width(index int) (int, bool) {
	if p.peek() != '*' {
		p.skip("0123456789")
		return index, false
	}
	from := p.pos
	if index >= 0 {
		from, index = index, -1
	}
	p.pos++
	p.consume(from, p.pos)
	return index, true
}

// precision parses the precision starting at ".", like width; ok is false
// for a malformed argument index.
func (p *formatParser) precision(index int) (rest int, starred, ok bool) {
	dot := p.pos
	p.pos++
	explicit, ok := p.index()
	if !ok {
		return 0, false, false
	}
	if explicit >= 0 {
		index = explicit
	}
	if p.peek() != '*' {
		p.skip("0123456789")
		return index, false, true
	}
	from := dot
	if explicit >= 0 {
		from, index = explicit-1, -1
	}
	p.pos++
	p.consume(from, p.pos)
	return index, true, true
}

func (p *formatParser) consume(from, to int) {
	p.operands = append(p.operands, pendingOperand{from: from, to: to, arg: p.next})
	p.next++
}

// index parses an optional explicit argument index "[n]", returning the
// offset of its "[" or -1 if there is none, and ok=false if it is
// malformed.
func (p *formatParser) index() (at int, ok bool) {
	if p.peek() != '[' {
		return -1, true
	}
	end := strings.IndexByte(p.format[p.pos:], ']')
	if end < 0 {
		return -1, false
	}
	n, err := strconv.Atoi(p.format[p.pos+1 : p.pos+end])
	if err != nil || n <= 0 {
		return -1, false
	}
	at = p.pos
	p.pos += end + 1
	p.next = p.first + n - 1
	return at, true
}

func (p *formatParser) peek() byte {
	if p.pos < len(p.format) {
		return p.format[p.pos]
	}
	return 0
}

func (p *formatParser) skip(set string) {
	for p.pos < len(p.format) && strings.IndexByte(set, p.format[p.pos]) >= 0 {
		p.pos++
	}
}
