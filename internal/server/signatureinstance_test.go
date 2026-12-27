package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

var instantiatedModule = map[string]string{
	goModName:    "module example.com/si\n\ngo 1.26\n",
	"lib/lib.go": "package lib\n\n// Put stores v under k.\nfunc Put[K comparable, V any](k K, v V) {}\n",
	"main.go":    "package main\n\nimport \"example.com/si/lib\"\n\nfunc main() {\n\tlib.Put[int, string](«arg»1, \"a\")\n}\n",
}

// A call with its type arguments written out is described by the function's
// name and documentation, like any other.
func TestHandleSignatureHelp_ExplicitTypeArguments(t *testing.T) {
	files, marks := renameMarks(instantiatedModule)
	s, paths := newIndexedServerOver(t, files)
	openDoc(t, s, paths["main.go"], files["main.go"])

	result, err := s.handleSignatureHelp(context.Background(), mustMarshal(t, &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths["main.go"])},
			Position:     marks["arg"].pos,
		},
	}))
	if err != nil {
		t.Fatalf("handleSignatureHelp: %v", err)
	}
	help, ok := result.(*protocol.SignatureHelp)
	if !ok || len(help.Signatures) != 1 {
		t.Fatalf("signature help = %v, want one signature", result)
	}
	signature := help.Signatures[0]
	if want := "Put(k int, v string)"; signature.Label != want {
		t.Errorf("signature = %q, want %q", signature.Label, want)
	}
	if got := fmt.Sprintf("%+v", signature.Documentation); !strings.Contains(got, "Put stores v under k.") {
		t.Errorf("signature documentation = %q, want the function's", got)
	}
}
