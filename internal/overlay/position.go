package overlay

import (
	"bytes"
	"fmt"
	"slices"
	"unicode/utf8"

	"go.lsp.dev/protocol"
)

// applyContentChanges applies a didChange notification's content changes to
// text in order, per the LSP contract that change i is computed against the
// document state produced by change i-1.
func applyContentChanges(text []byte, changes []protocol.TextDocumentContentChangeEvent) ([]byte, error) {
	for _, ch := range changes {
		switch c := ch.(type) {
		case *protocol.TextDocumentContentChangeWholeDocument:
			text = []byte(c.Text)
		case *protocol.TextDocumentContentChangePartial:
			start, ok := byteOffsetForUTF16Position(text, c.Range.Start)
			if !ok {
				return nil, fmt.Errorf("overlay: invalid range start %+v", c.Range.Start)
			}
			end, ok := byteOffsetForUTF16Position(text, c.Range.End)
			if !ok || end < start {
				return nil, fmt.Errorf("overlay: invalid range end %+v", c.Range.End)
			}
			merged := make([]byte, 0, len(text)-(end-start)+len(c.Text))
			merged = append(merged, text[:start]...)
			merged = append(merged, c.Text...)
			merged = append(merged, text[end:]...)
			text = merged
		default:
			return nil, fmt.Errorf("overlay: unsupported content change type %T", ch)
		}
	}
	return text, nil
}

// byteOffsetForUTF16Position converts an LSP Position (UTF-16 line/character
// offsets) to a byte offset into text. It returns false if pos names a line
// or character position past the end of text or lands inside a UTF-16
// surrogate pair.
func byteOffsetForUTF16Position(text []byte, pos protocol.Position) (int, bool) {
	i := 0
	for line := uint32(0); line < pos.Line; {
		if i >= len(text) {
			return 0, false
		}
		r, size := utf8.DecodeRune(text[i:])
		i += size
		if r == '\n' {
			line++
		}
	}
	col := uint32(0)
	for i < len(text) {
		r, size := utf8.DecodeRune(text[i:])
		if r == '\n' {
			break
		}
		if col == pos.Character {
			return i, true
		}
		col += utf16Units(r)
		if col > pos.Character {
			return 0, false
		}
		i += size
	}
	if col == pos.Character {
		return i, true
	}
	return 0, false
}

// UTF16PositionForByteOffset converts a byte offset into text to an LSP
// Position (UTF-16 line/character offsets), the inverse of
// byteOffsetForUTF16Position. Used to report diagnostics computed from
// go/token byte offsets in LSP coordinates.
func UTF16PositionForByteOffset(text []byte, offset int) (protocol.Position, bool) {
	if offset < 0 || offset > len(text) {
		return protocol.Position{}, false
	}
	line := uint32(bytes.Count(text[:offset], newline)) //nolint:gosec // a text has far fewer than 2^32 lines
	lineStart := bytes.LastIndexByte(text[:offset], '\n') + 1
	col := uint32(0)
	for i := lineStart; i < offset; {
		r, size := utf8.DecodeRune(text[i:])
		col += utf16Units(r)
		i += size
	}
	return protocol.Position{Line: line, Character: col}, true
}

// UTF16PositionConverter converts byte offsets into one text to LSP UTF-16
// Positions like UTF16PositionForByteOffset, for a caller that converts many
// offsets of the same text.
//
// Offsets may come in any order. It finds an offset's line in a table built
// once, so a conversion costs at most the length of that line, and offsets
// ascending along a line cost its length only once.
type UTF16PositionConverter struct {
	text   []byte
	starts []int // the offset each line starts at, built on first use
	pos    int
	line   int
	col    uint32
}

// NewUTF16PositionConverter returns a converter for text.
func NewUTF16PositionConverter(text []byte) *UTF16PositionConverter {
	return &UTF16PositionConverter{text: text}
}

// Position converts offset to its UTF-16 line/character Position. It returns
// false for an offset outside [0, len(text)].
func (c *UTF16PositionConverter) Position(offset int) (protocol.Position, bool) {
	if offset < 0 || offset > len(c.text) {
		return protocol.Position{}, false
	}
	if c.starts == nil {
		c.starts = lineStarts(c.text)
	}
	line, found := slices.BinarySearch(c.starts, offset)
	if !found {
		line--
	}
	return c.positionOnLine(line, offset), true
}

func (c *UTF16PositionConverter) positionOnLine(line, offset int) protocol.Position {
	if line != c.line || offset < c.pos {
		c.line, c.pos, c.col = line, c.starts[line], 0
	}
	for c.pos < offset {
		r, size := utf8.DecodeRune(c.text[c.pos:])
		c.pos += size
		c.col += utf16Units(r)
	}
	return protocol.Position{Line: uint32(c.line), Character: c.col} //nolint:gosec // a text has far fewer than 2^32 lines
}

// Range converts the offsets [start, end) to an LSP Range.
func (c *UTF16PositionConverter) Range(start, end int) (protocol.Range, bool) {
	s, ok := c.Position(start)
	if !ok {
		return protocol.Range{}, false
	}
	e, ok := c.Position(end)
	if !ok {
		return protocol.Range{}, false
	}
	return protocol.Range{Start: s, End: e}, true
}

// SourceRange converts a span with 1-based line and byte columns to an LSP
// range and returns the span's starting byte offset.
func (c *UTF16PositionConverter) SourceRange(line, col, endCol uint32) (protocol.Range, int, bool) {
	if c.starts == nil {
		c.starts = lineStarts(c.text)
	}
	n := int(line) - 1
	if n < 0 || n >= len(c.starts) {
		return protocol.Range{}, 0, false
	}
	start := c.starts[n]
	end := len(c.text)
	if n+1 < len(c.starts) {
		end = c.starts[n+1] - 1
	}
	from, to := int(col)-1, int(endCol)-1
	if from < 0 || to < 0 || from > end-start || to > end-start {
		return protocol.Range{}, 0, false
	}
	return protocol.Range{Start: c.positionOnLine(n, start+from), End: c.positionOnLine(n, start+to)}, start + from, true
}

func lineStarts(text []byte) []int {
	starts := make([]int, 1, bytes.Count(text, newline)+1)
	for i := 0; ; {
		next := bytes.IndexByte(text[i:], '\n')
		if next < 0 {
			return starts
		}
		i += next + 1
		starts = append(starts, i)
	}
}

var newline = []byte{'\n'}

func utf16Units(r rune) uint32 {
	if r > 0xffff {
		return 2
	}
	return 1
}
