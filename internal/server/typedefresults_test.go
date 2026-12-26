package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Every result of a function is a location.
func TestHandleTypeDefinition_EveryResult(t *testing.T) {
	s, snap, _ := newTestServer(t)
	path := snap.Packages["example.com/servermod/greet"].GoFiles[0]
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data) + "\ntype resultA struct{}\n\ntype resultB int\n\nfunc results() (resultA, resultB) { return resultA{}, 0 }\n"
	didOpenFile(t, s, path, text)
	before := text[:strings.LastIndex(text, "results()")]
	at := protocol.Position{
		Line:      uint32(strings.Count(before, "\n")),                       //nolint:gosec // a fixture's size
		Character: uint32(len(before) - strings.LastIndex(before, "\n") - 1), //nolint:gosec // a fixture's size
	}

	result, err := s.handleTypeDefinition(context.Background(), mustMarshal(t, &protocol.TypeDefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     at,
		},
	}))
	if err != nil {
		t.Fatalf("handleTypeDefinition: %v", err)
	}
	if locs, ok := result.(protocol.LocationSlice); !ok || len(locs) != 2 {
		t.Errorf("handleTypeDefinition = %#v, want two locations", result)
	}
}
