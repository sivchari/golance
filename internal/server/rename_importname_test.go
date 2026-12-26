package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const importNameSource = `package p

import (
	"strings"

	text "text/template"
)

var taken = 1

func use(sep string) (string, *text.Template) {
	local := strings.Repeat(sep, taken)
	return local, text.New("x")
}
`

func TestHandleRename_ImportName(t *testing.T) {
	tests := []struct {
		name, at, newName string
		occurrence        int
		want              []string // lines of the result
		refusal           string
	}{
		{name: "adds an alias", at: "strings", occurrence: 1, newName: "text2", want: []string{`text2 "strings"`, "text2.Repeat"}},
		{name: "changes an alias", at: "text", occurrence: 1, newName: "tmpl", want: []string{`tmpl "text/template"`, "*tmpl.Template", "tmpl.New"}},
		{name: "removes an alias", at: "text", occurrence: 2, newName: "template", want: []string{`"text/template"`, "*template.Template"}},
		{name: "a package member", at: "strings", occurrence: 1, newName: "taken", refusal: "already declared"},
		{name: "another import", at: "strings", occurrence: 1, newName: "text", refusal: "already imported"},
		{name: "a local of a use", at: "strings", occurrence: 1, newName: "sep", refusal: "shadowed"},
		{name: "a predeclared name in use", at: "strings", occurrence: 1, newName: "string", refusal: "shadow the predeclared"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newActionServer(t, map[string]string{"p/p.go": importNameSource}, codeActionClient{})
			file := filepath.Join(root, "p", "p.go")
			at := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     identPositionIn(t, file, mustReadFile(t, file), tt.at, tt.occurrence),
			}
			prepared, err := s.handlePrepareRename(context.Background(), mustMarshal(t, &protocol.PrepareRenameParams{TextDocumentPositionParams: at}))
			if err != nil || prepared == nil {
				t.Fatalf("prepare rename = %v, %v, want a range", prepared, err)
			}
			result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{TextDocumentPositionParams: at, NewName: tt.newName}))
			if tt.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) {
					t.Fatalf("rename to %s = %v, %v, want a refusal about %q", tt.newName, result, err, tt.refusal)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			edit, ok := result.(*protocol.WorkspaceEdit)
			if !ok {
				t.Fatalf("rename = %#v, want a WorkspaceEdit", result)
			}
			applyWorkspaceEdit(t, root, edit)
			got := string(mustReadFile(t, file))
			for _, line := range tt.want {
				if !strings.Contains(got, line) {
					t.Errorf("result lacks %q:\n%s", line, got)
				}
			}
		})
	}
}
