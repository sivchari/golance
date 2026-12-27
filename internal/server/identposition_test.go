package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestNavigation_EndOfIdentifier pins that a cursor just past a word, where
// editors leave it, names that word.
func TestNavigation_EndOfIdentifier(t *testing.T) {
	s, snap, _ := newTestServer(t)
	file := snap.Packages["example.com/servermod/depuse"].GoFiles[0]
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	start := identPositionIn(t, file, data, "Greeting", 1)
	end := start
	end.Character += uint32(len("Greeting"))
	at := func(pos protocol.Position) json.RawMessage {
		return mustMarshal(t, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     pos,
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: true},
		})
	}

	tests := []struct {
		name   string
		handle func(context.Context, json.RawMessage) (any, error)
	}{
		{"definition", s.handleDefinition},
		{"references", s.handleReferences},
		{"hover", s.handleHover},
		{"documentHighlight", s.handleDocumentHighlight},
		{"prepareRename", s.handlePrepareRename},
		{"typeDefinition", s.handleTypeDefinition},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer := func(pos protocol.Position) string {
				result, err := tt.handle(context.Background(), at(pos))
				if err != nil {
					t.Fatalf("%s at %+v: %v", tt.name, pos, err)
				}
				b, err := json.Marshal(result)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				return string(b)
			}
			want := answer(start)
			if want == "null" || want == "[]" {
				t.Fatalf("%s at the word's start: %s, want an answer", tt.name, want)
			}
			if got := answer(end); got != want {
				t.Errorf("%s just past the word = %s, want %s", tt.name, got, want)
			}
		})
	}
}
