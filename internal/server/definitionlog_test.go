package server

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// A target the index records nothing about, answered all the same, is not
// worth a log line.
func TestHandleDefinition_UnrecordedTargetNotLogged(t *testing.T) {
	f := newHoverFixture(t)
	var logged bytes.Buffer
	f.s.logger = log.New(&logged, "", 0)

	i := strings.Index(hoverParityMain, "b.Grow") + len("b.")
	line, col := lineColForByteOffset([]byte(hoverParityMain), i)
	result, err := f.s.handleDefinition(context.Background(), mustMarshal(t, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(f.file)},
			Position:     protocol.Position{Line: line - 1, Character: col - 1},
		},
	}))
	if err != nil {
		t.Fatalf("handleDefinition: %v", err)
	}
	locs, ok := result.(protocol.LocationSlice)
	if !ok || len(locs) != 1 || locs[0].URI.FsPath() != f.builder {
		t.Fatalf("definition = %+v, want Grow in %s", result, f.builder)
	}
	if strings.Contains(logged.String(), "server: definition at") {
		t.Errorf("logged %q, want nothing about the definition", logged.String())
	}
}
