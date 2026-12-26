package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Every file of notes is left out of the build, so the import graph has no
// package for the directory.
func TestHandleRename_DirectoryBuildConstraintsLeaveOut(t *testing.T) {
	files := map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
		"notes/print.go": `//go:build tools

package main

type printer struct{ repo string }

func (p printer) String() string { return p.repo }
`,
		"notes/main.go": "//go:build tools\n\npackage main\n\nfunc main() { _ = printer{repo: \"r\"}.String() }\n",
	}
	s, root := newActionServer(t, files, codeActionClient{})
	file := filepath.Join(root, "notes", "print.go")
	at := protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
		Position:     identPositionIn(t, file, mustReadFile(t, file), "repo", 1),
	}
	prepared, err := s.handlePrepareRename(context.Background(), mustMarshal(t, &protocol.PrepareRenameParams{TextDocumentPositionParams: at}))
	if err != nil || prepared == nil {
		t.Fatalf("prepare rename = %v, %v, want a range", prepared, err)
	}
	result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{TextDocumentPositionParams: at, NewName: "repository"}))
	if err != nil {
		t.Fatal(err)
	}
	edit, ok := result.(*protocol.WorkspaceEdit)
	if !ok {
		t.Fatalf("rename = %#v, want a WorkspaceEdit", result)
	}
	applyWorkspaceEdit(t, root, edit)
	for _, name := range []string{"print.go", "main.go"} {
		path := filepath.Join(root, "notes", name)
		if got := string(mustReadFile(t, path)); strings.Contains(got, "repo ") || strings.Contains(got, "repo:") || !strings.Contains(got, "repository") {
			t.Errorf("%s not renamed:\n%s", name, got)
		}
	}
}
