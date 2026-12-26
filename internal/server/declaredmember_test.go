package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Signature help and the call hierarchy of a dependency's method reached
// through a type another package defines from its interface answer from the
// declaration.
func TestSignatureHelp_DependencyMethodOfUnimportedPackage(t *testing.T) {
	files, marks := renameMarks(unimportedDependency)
	for _, setup := range []struct {
		name   string
		server func(t *testing.T) (*Server, map[string]string)
	}{
		{"indexed at once", func(t *testing.T) (*Server, map[string]string) { return newIndexedServerOver(t, files) }},
		{"main reindexed alone", func(t *testing.T) (*Server, map[string]string) { return newReindexedServerOver(t, files) }},
	} {
		t.Run(setup.name, func(t *testing.T) {
			s, paths := setup.server(t)
			openDoc(t, s, paths["main.go"], files["main.go"])
			use := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths["main.go"])},
				Position:     marks["method"].pos,
			}

			result, err := s.handlePrepareCallHierarchy(context.Background(), mustMarshal(t, &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: use}))
			if err != nil {
				t.Fatalf("handlePrepareCallHierarchy: %v", err)
			}
			decl := marks["idecl"]
			items, ok := result.([]protocol.CallHierarchyItem)
			if !ok || len(items) != 1 {
				t.Errorf("call hierarchy of the method = %v, want one item", result)
			} else if !sameFile(t, items[0].URI.FsPath(), paths[decl.file]) || items[0].SelectionRange.Start != decl.pos {
				t.Errorf("call hierarchy of the method = %s:%v, want %s:%v", items[0].URI.FsPath(), items[0].SelectionRange.Start, decl.file, decl.pos)
			}

			use.Position.Character += uint32(len("Get("))
			result, err = s.handleSignatureHelp(context.Background(), mustMarshal(t, &protocol.SignatureHelpParams{TextDocumentPositionParams: use}))
			if err != nil {
				t.Fatalf("handleSignatureHelp: %v", err)
			}
			help, ok := result.(*protocol.SignatureHelp)
			if !ok || len(help.Signatures) != 1 {
				t.Fatalf("signature help = %v, want one signature", result)
			}
			if got := fmt.Sprintf("%+v", help.Signatures[0].Documentation); !strings.Contains(got, "Get gets it.") {
				t.Errorf("signature documentation = %q, want the method's doc", got)
			}
		})
	}
}
