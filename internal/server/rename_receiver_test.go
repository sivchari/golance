package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rename"
)

const receiverSource = `package p

type T struct{ n int }

func (opts *T) First() int { return opts.n }

func (opts *T) Second() int { return opts.n }
`

// As gopls, only renaming where a receiver is declared renames the receivers
// of the type's other methods.
func TestHandleRename_Receiver(t *testing.T) {
	tests := []struct {
		name       string
		occurrence int
		renamed    int // identifiers
	}{
		{name: "at the declaration", occurrence: 1, renamed: 4},
		{name: "at a use", occurrence: 2, renamed: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newActionServer(t, map[string]string{"p/p.go": receiverSource}, codeActionClient{})
			file := filepath.Join(root, "p", "p.go")
			position := identPositionIn(t, file, mustReadFile(t, file), "opts", tt.occurrence)

			// The full analysis, which answers what the handler's direct path
			// declines.
			offset, ok := byteOffsetForPosition(mustReadFile(t, file), position)
			if !ok {
				t.Fatal("no offset")
			}
			a, err := rename.Analyze(context.Background(), s.renameSource(context.Background(), s.workspace(), nil), []rename.Position{{File: file, Offset: offset}}, "o")
			if err != nil {
				t.Fatal(err)
			}
			if got := len(a.Edits[file]); got != tt.renamed {
				t.Errorf("full analysis renames %d identifiers, want %d", got, tt.renamed)
			}

			result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     position,
				},
				NewName: "o",
			}))
			if err != nil {
				t.Fatal(err)
			}
			edit, ok := result.(*protocol.WorkspaceEdit)
			if !ok {
				t.Fatalf("rename = %#v, want a WorkspaceEdit", result)
			}
			applyWorkspaceEdit(t, root, edit)
			got := string(mustReadFile(t, file))
			if renamed := 4 - strings.Count(got, "opts"); renamed != tt.renamed {
				t.Errorf("renamed %d identifiers, want %d:\n%s", renamed, tt.renamed, got)
			}
		})
	}
}
