package server

import (
	"context"
	"slices"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
)

// A client that declares no hierarchy of symbols gets the top-level ones as a
// flat list, and only the token kinds it lists, as from gopls.
func TestHandlers_ShapedByClientCapabilities(t *testing.T) {
	s, snap, _ := newTestServer(t)
	path := snap.Packages["example.com/servermod/greet"].GoFiles[0]
	doc := protocol.TextDocumentIdentifier{URI: uri.File(path)}

	var p protocol.InitializeParams
	p.Capabilities.TextDocument = &protocol.TextDocumentClientCapabilities{
		SemanticTokens: protocol.SemanticTokensClientCapabilities{TokenTypes: []string{"keyword"}},
	}
	s.flatSymbols.Store(!clientOutlines(&p))
	s.tokenFilter.Store(clientTokenFilter(&p))

	symbols, err := s.handleDocumentSymbol(context.Background(), mustMarshal(t, &protocol.DocumentSymbolParams{TextDocument: doc}))
	if err != nil {
		t.Fatalf("handleDocumentSymbol: %v", err)
	}
	if _, ok := symbols.(protocol.SymbolInformationSlice); !ok {
		t.Errorf("handleDocumentSymbol = %T, want protocol.SymbolInformationSlice", symbols)
	}

	result, err := s.handleSemanticTokensFull(context.Background(), mustMarshal(t, &protocol.SemanticTokensParams{TextDocument: doc}))
	if err != nil {
		t.Fatalf("handleSemanticTokensFull: %v", err)
	}
	tokens, ok := result.(*protocol.SemanticTokens)
	if !ok || len(tokens.Data) == 0 {
		t.Fatalf("handleSemanticTokensFull = %#v, want tokens", result)
	}
	keyword := uint32(slices.Index(langfeat.TokenKindNames, "keyword")) //nolint:gosec // a small index
	for i := 3; i < len(tokens.Data); i += 5 {
		if tokens.Data[i] != keyword {
			t.Fatalf("token type %d, want only keywords (%d)", tokens.Data[i], keyword)
		}
	}
}
