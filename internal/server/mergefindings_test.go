package server

import (
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/analysis"
)

// TestMergeFindings_Tags covers the tags of a finding that repeats a type
// error: the error takes them if both are about the same range, as in gopls.
func TestMergeFindings_Tags(t *testing.T) {
	const msg = "too many return values"
	typed := protocol.Diagnostic{
		Range:   protocol.Range{Start: protocol.Position{Line: 3, Character: 8}, End: protocol.Position{Line: 3, Character: 9}},
		Message: protocol.String(msg),
	}
	tests := []struct {
		name       string
		start      uint32
		wantTagged bool
	}{
		{"same_range", 8, true},
		// A finding about part of the error says nothing about the rest.
		{"narrower_range", 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			finding := analysis.Diagnostic{
				Start:   analysis.Position{Line: 3, Col: tt.start},
				End:     analysis.Position{Line: 3, Col: 9},
				Message: msg,
				Tags:    []analysis.Tag{analysis.TagUnnecessary},
			}
			typedDiags := []protocol.Diagnostic{typed}
			got := mergeFindings(typedDiags, []analysis.Diagnostic{finding})
			if len(got) != 1 {
				t.Fatalf("got %d diagnostics, want the finding merged: %+v", len(got), got)
			}
			if tagged := got[0].Tags.Len() == 1; tagged != tt.wantTagged {
				t.Errorf("tags = %v, want tagged %v", got[0].Tags.Slice(), tt.wantTagged)
			}
			if typedDiags[0].Tags.Len() != 0 {
				t.Error("the type check's own diagnostic was changed")
			}
		})
	}
}
