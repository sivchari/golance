package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rpc"
)

// These requests read nothing but syntax, so they wait neither for the
// workspace to load nor for a package to be type-checked.
func TestSyntaxRequests_BeforeTheWorkspaceLoads_AnswerFromSyntax(t *testing.T) {
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	// A request that waits for the workspace gives up when this expires.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "lone.go")
	src := "//go:generate echo lone\npackage lone\n\nimport (\n\t\"fmt\"\n)\n\nfunc Lone() {\n\tfmt.Println()\n}\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	doc := protocol.TextDocumentIdentifier{URI: uri.File(path)}

	symbols, err := s.handleDocumentSymbol(ctx, mustMarshal(t, &protocol.DocumentSymbolParams{TextDocument: doc}))
	if err != nil {
		t.Fatalf("handleDocumentSymbol: %v", err)
	}
	if got, ok := symbols.(protocol.DocumentSymbolSlice); !ok || len(got) != 1 || got[0].Name != "Lone" {
		t.Errorf("handleDocumentSymbol = %#v, want the symbol Lone", symbols)
	}

	ranges, err := s.handleFoldingRange(ctx, mustMarshal(t, &protocol.FoldingRangeParams{TextDocument: doc}))
	if err != nil {
		t.Fatalf("handleFoldingRange: %v", err)
	}
	if got, ok := ranges.([]protocol.FoldingRange); !ok || len(got) != 2 {
		t.Errorf("handleFoldingRange = %#v, want the import block and the body of Lone", ranges)
	}


	lenses, err := s.handleCodeLens(ctx, mustMarshal(t, &protocol.CodeLensParams{TextDocument: doc}))
	if err != nil {
		t.Fatalf("handleCodeLens: %v", err)
	}
	if got, ok := lenses.([]protocol.CodeLens); !ok || len(got) != 2 {
		t.Errorf("handleCodeLens = %#v, want the two go generate lenses", lenses)
	}
}
