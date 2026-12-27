package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
)

// An editor may ask past the end of the document, or of a line: that is the
// end. A hint outside the range asked for, or of a kind turned off, is left
// out. Accepting a composite literal's hint keys its fields.
func TestHandleInlayHint_RangeAndEdits(t *testing.T) {
	s, snap, _ := newTestServer(t)
	path := snap.Packages["example.com/servermod/greet"].GoFiles[0]
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data) + "\ntype rangePoint struct{ X int }\n\nvar _ = rangePoint{1}\n"
	didOpenFile(t, s, path, text)

	tests := []struct {
		name   string
		end    protocol.Position
		off    bool // compositeLiteralFields turned off
		hidden bool
	}{
		{name: "the end of the document", end: endOf(text)},
		{name: "a line past it", end: protocol.Position{Line: endOf(text).Line + 100}},
		{name: "a column past the last line", end: protocol.Position{Line: endOf(text).Line - 1, Character: 1000}},
		{name: "a range ending before the literal", end: protocol.Position{Line: endOf(text).Line - 1}, hidden: true},
		{name: "its kind turned off", end: endOf(text), off: true, hidden: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s.setHintsEnabled(langfeat.ResolveHints(map[string]bool{"compositeLiteralFields": !tt.off}))
			result, err := s.handleInlayHint(context.Background(), mustMarshal(t, &protocol.InlayHintParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
				Range:        protocol.Range{End: tt.end},
			}))
			if err != nil {
				t.Fatalf("handleInlayHint: %v", err)
			}
			hints, ok := result.([]protocol.InlayHint)
			if !ok {
				t.Fatalf("handleInlayHint = %T, want []protocol.InlayHint", result)
			}
			i := slices.IndexFunc(hints, func(h protocol.InlayHint) bool { return h.Label == protocol.String("X:") })
			if (i < 0) != tt.hidden {
				t.Fatalf("handleInlayHint = %+v, want the field name of rangePoint{1} left out: %v", hints, tt.hidden)
			}
			if tt.hidden {
				return
			}
			h := hints[i]
			want := protocol.TextEdit{Range: protocol.Range{Start: h.Position, End: h.Position}, NewText: "X:"}
			if len(h.TextEdits) != 1 || h.TextEdits[0] != want {
				t.Errorf("edits of %q = %+v, want %+v", h.Label, h.TextEdits, want)
			}
		})
	}
}
