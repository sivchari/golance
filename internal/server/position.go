package server

import (
	"bytes"
	"math"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/overlay"
)

// byteOffsetForPosition converts an LSP Position to a byte offset into text.
func byteOffsetForPosition(text []byte, pos protocol.Position) (int, bool) {
	offset, _, ok := overlay.ByteOffsetForUTF16Position(text, pos)
	return offset, ok
}

// lineColForByteOffset converts a 0-based byte offset into text to a
// 1-based line and 1-based byte column: the coordinate system
// internal/xref and internal/store use (matching go/token.Position, whose
// doc says "Column is the column number, in bytes, starting at 1"). offset
// must be in [0, len(text)].
func lineColForByteOffset(text []byte, offset int) (line, col uint32) {
	line = 1
	lineStart := 0
	for i := 0; i < offset && i < len(text); i++ {
		if text[i] == '\n' {
			line++
			lineStart = i + 1
		}
	}
	// lineStart <= offset always holds here (the loop only ever sets
	// lineStart to i+1 for an i < offset), so this is never negative in
	// practice; guarded explicitly rather than relying on that invariant.
	d := offset - lineStart
	if d < 0 {
		d = 0
	}
	if d > math.MaxUint32 {
		d = math.MaxUint32
	}
	return line, uint32(d) + 1
}

// byteOffsetForLineCol converts a 1-based line number and 1-based byte
// column (the coordinate system internal/xref and internal/store use) to a
// 0-based byte offset into text: the inverse of lineColForByteOffset. ok is
// false if line or col is out of range for text.
func byteOffsetForLineCol(text []byte, line, col uint32) (int, bool) {
	if line == 0 || col == 0 {
		return 0, false
	}
	i := 0
	for l := uint32(1); l < line; l++ {
		nl := bytes.IndexByte(text[i:], '\n')
		if nl < 0 {
			return 0, false
		}
		i += nl + 1
	}
	lineEnd := len(text)
	if nl := bytes.IndexByte(text[i:], '\n'); nl >= 0 {
		lineEnd = i + nl
	}
	offset := i + int(col) - 1
	if offset < i || offset > lineEnd {
		return 0, false
	}
	return offset, true
}

// xrefRangeToLSP converts a single-line span given in internal/xref's
// 1-based line/byte-column coordinates ([col, endCol) on line) into an LSP
// Range against text's current content.
func xrefRangeToLSP(text []byte, line, col, endCol uint32) (protocol.Range, bool) {
	startOff, ok := byteOffsetForLineCol(text, line, col)
	if !ok {
		return protocol.Range{}, false
	}
	endOff, ok := byteOffsetForLineCol(text, line, endCol)
	if !ok {
		return protocol.Range{}, false
	}
	start, ok := overlay.UTF16PositionForByteOffset(text, startOff)
	if !ok {
		return protocol.Range{}, false
	}
	end, ok := overlay.UTF16PositionForByteOffset(text, endOff)
	if !ok {
		return protocol.Range{}, false
	}
	return protocol.Range{Start: start, End: end}, true
}

// offsetRangeToLSP converts a [start, end) byte-offset span (the coordinate
// system internal/langfeat uses) into an LSP Range against text's current
// content.
func offsetRangeToLSP(text []byte, start, end int) (protocol.Range, bool) {
	sp, ok := overlay.UTF16PositionForByteOffset(text, start)
	if !ok {
		return protocol.Range{}, false
	}
	ep, ok := overlay.UTF16PositionForByteOffset(text, end)
	if !ok {
		return protocol.Range{}, false
	}
	return protocol.Range{Start: sp, End: ep}, true
}
