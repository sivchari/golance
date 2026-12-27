package server

import (
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/langfeat"
)

// documentSymbolKind has no interface bucket: a langfeat.SymbolType is a
// struct, an interface or another defined type alike.
func TestDocumentSymbolKind_NoInterfaceDistinction(t *testing.T) {
	got := documentSymbolKind(langfeat.SymbolType)
	if got != protocol.SymbolKindStruct {
		t.Fatalf("documentSymbolKind(SymbolType) = %v, want SymbolKindStruct (this test's own doc explains why an interface declaration gets the same kind)", got)
	}
}
