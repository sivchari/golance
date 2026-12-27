package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

func TestDocumentHighlight_ReadAndWrite(t *testing.T) {
	cp, path, text, offset := openAt(t, "highlight", "highlight.go", "return ‸total")

	got, err := langfeat.DocumentHighlight(cp, path, offset)
	if err != nil {
		t.Fatalf("DocumentHighlight: %v", err)
	}
	// The cursor is on a return operand, so the result it fills is related
	// too, as in gopls.
	if len(got) != 4 {
		t.Fatalf("DocumentHighlight returned %d occurrences, want 4: %+v", len(got), got)
	}

	declOffset := mustIndex(t, text, "total := 0")
	assignOffset := mustIndex(t, text, "total += v")
	returnOffset := mustIndex(t, text, "return total") + len("return ")

	resultOffset := mustIndex(t, text, "[]int) int") + len("[]int) ")

	wantKind := map[int]langfeat.HighlightKind{
		resultOffset: langfeat.HighlightText,
		declOffset:   langfeat.HighlightWrite,
		assignOffset: langfeat.HighlightWrite,
		returnOffset: langfeat.HighlightRead,
	}
	for _, h := range got {
		want, ok := wantKind[h.Range.StartOffset]
		if !ok {
			t.Errorf("unexpected highlight at offset %d: %+v", h.Range.StartOffset, h)
			continue
		}
		if h.Kind != want {
			t.Errorf("highlight at offset %d: Kind = %v, want %v", h.Range.StartOffset, h.Kind, want)
		}
	}
}

func TestDocumentHighlight_NoIdentifier(t *testing.T) {
	cp, path, _, offset := openAt(t, "highlight", "highlight.go", "‸\n\n// Accumulate")

	got, err := langfeat.DocumentHighlight(cp, path, offset)
	if err != nil {
		t.Fatalf("DocumentHighlight: %v", err)
	}
	if got != nil {
		t.Errorf("DocumentHighlight = %+v, want nil (no identifier at offset)", got)
	}
}
