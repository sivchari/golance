package golance_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestE2EInlayHint drives a real golance binary over stdio and verifies
// textDocument/inlayHint end to end: a session with no "hints"
// initializationOption returns both an assignVariableTypes and a
// parameterNames hint.
func TestE2EInlayHint(t *testing.T) {
	skipUnlessE2E(t)

	root, _ := writeE2EModule(t)
	const inlaySrc = `package inlaydemo

func addNamed(x, y int) int { return x + y }

// Demo calls addNamed and assigns its result.
func Demo() int {
	total := addNamed(1, 2)
	return total
}
`
	inlayFile := writeE2EFile(t, root, "inlaydemo/inlaydemo.go", inlaySrc)

	c := startClient(t, root)
	c.initialize(t, root)
	c.openFile(t, inlayFile)

	hints := requestInlayHints(t, c, inlayFile, protocol.Range{End: endOfDocument(inlaySrc)})
	if !hasInlayHintLabel(hints, "int") {
		t.Errorf("inlay hints = %+v, want an assignVariableTypes %q hint", hints, "int")
	}
	if !hasInlayHintLabel(hints, "x:") || !hasInlayHintLabel(hints, "y:") {
		t.Errorf("inlay hints = %+v, want parameterNames %q and %q hints", hints, "x:", "y:")
	}
}

// requestInlayHints sends textDocument/inlayHint for path over rng.
func requestInlayHints(t *testing.T, c *lspClient, path string, rng protocol.Range) []protocol.InlayHint {
	t.Helper()
	resp := c.call(t, protocol.MethodTextDocumentInlayHint, &protocol.InlayHintParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
		Range:        rng,
	}, e2eRequestBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("inlayHint failed: %s", resp.Error)
	}
	var hints []protocol.InlayHint
	if err := protocol.Unmarshal(resp.Result, &hints); err != nil {
		t.Fatalf("unmarshal inlayHint result: %v", err)
	}
	return hints
}

// hasInlayHintLabel reports whether any of hints has label as its (plain
// string) Label.
func hasInlayHintLabel(hints []protocol.InlayHint, label string) bool {
	for _, h := range hints {
		if s, ok := h.Label.(protocol.String); ok && string(s) == label {
			return true
		}
	}
	return false
}

// endOfDocument returns src's end position, in the 0-based line/character
// coordinates textDocument/inlayHint's Range.End takes.
func endOfDocument(src string) protocol.Position {
	lines := strings.Split(src, "\n")
	last := len(lines) - 1
	if last < 0 || last > math.MaxUint32 {
		panic(fmt.Sprintf("endOfDocument: line count %d out of uint32 range", len(lines)))
	}
	lineLen := len(lines[last])
	if lineLen < 0 || lineLen > math.MaxUint32 {
		panic(fmt.Sprintf("endOfDocument: last line length %d out of uint32 range", lineLen))
	}
	return protocol.Position{Line: uint32(last), Character: uint32(lineLen)}
}
