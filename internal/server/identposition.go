package server

import (
	"context"
	"unicode"
	"unicode/utf8"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// identifierAt is checkedFile for a query about the word at pos that needs its
// types: while the check lacks imports an index being built will give, it
// waits for them.
func (s *Server) identifierAt(ctx context.Context, u uri.URI, pos protocol.Position) checkedFileResult {
	var cf checkedFileResult
	if err := s.untilKnown(ctx, func() (unknown bool) {
		cf = s.checkedFile(ctx, u, pos)
		return cf.ok && cf.cp.Partial()
	}); err != nil {
		return checkedFileResult{path: cf.path}
	}
	if cf.ok {
		cf.offset = ontoWord(cf.text, cf.offset)
	}
	return cf
}

// identifierInFile is identifierAt for a query that reads only what is known
// about the file asked about, see resolveFile.
func (s *Server) identifierInFile(ctx context.Context, u uri.URI, pos protocol.Position) checkedFileResult {
	cf := s.checkedFileFrom(ctx, u, pos, s.resolveFile)
	if cf.ok {
		cf.offset = ontoWord(cf.text, cf.offset)
	}
	return cf
}

// ontoWord returns offset moved back onto the word it immediately follows
// when no word starts or continues at offset: editors leave the cursor just
// past a word, and a query from there is about it, as with gopls.
func ontoWord(text []byte, offset int) int {
	if offset < 0 || offset > len(text) {
		return offset
	}
	if r, _ := utf8.DecodeRune(text[offset:]); isWordRune(r) {
		return offset
	}
	if r, size := utf8.DecodeLastRune(text[:offset]); isWordRune(r) {
		return offset - size
	}
	return offset
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
