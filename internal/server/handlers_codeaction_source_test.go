package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const fixAllFixture = `package p

type T struct{ a int }

var V = []T{T{1}, T{2}}

func F(s []int, m map[int]int) []int {
	for _ = range m {
	}
	return s[1:len(s)]
}

func unused() {}
`

const fixedAll = `package p

type T struct{ a int }

var V = []T{{1}, {2}}

func F(s []int, m map[int]int) []int {
	for range m {
	}
	return s[1:]
}

func unused() {}
`

// onSave is how an editor asks for source.fixAll when saving.
var onSave = protocol.CodeActionContext{
	Only:        []protocol.CodeActionKind{protocol.CodeActionKindSourceFixAll},
	TriggerKind: protocol.CodeActionTriggerKindAutomatic,
}

func fixAllFiles() map[string]string {
	return map[string]string{
		"p/p.go":     fixAllFixture,
		"p/other.go": "package p\n\nfunc G(s []int) []int { return s[0:len(s)] }\n",
	}
}

func TestHandleCodeAction_FixAll(t *testing.T) {
	s, root := newActionServer(t, fixAllFiles(), codeActionClient{resolve: true, documentChanges: true})
	path := filepath.Join(root, "p", "p.go")
	openDoc(t, s, path, fixAllFixture)

	actions := codeActionsAt(t, s, path, spanOf(t, path, "package"), onSave)
	if len(actions) != 1 || actions[0].Kind == nil || *actions[0].Kind != protocol.CodeActionKindSourceFixAll {
		t.Fatalf("actions = %+v, want one source.fixAll", actions)
	}
	edit := actions[0].Edit
	if edit == nil && actions[0].Data != nil {
		resolved, err := resolveAction(s, &actions[0])
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		edit = resolved.Edit
	}
	if edit == nil || len(edit.DocumentChanges) != 1 {
		t.Fatalf("edit = %+v, want one document", edit)
	}
	doc, ok := edit.DocumentChanges[0].(*protocol.TextDocumentEdit)
	if !ok || doc.TextDocument.URI != uri.File(path) || doc.TextDocument.Version == nil || *doc.TextDocument.Version != 1 {
		t.Fatalf("document change = %+v, want version 1 of the file", edit.DocumentChanges[0])
	}
	applyWorkspaceEdit(t, root, edit)
	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != fixedAll {
		t.Errorf("fixed =\n%s\nwant:\n%s", got, fixedAll)
	}
}

func TestHandleCodeAction_FixAllListing(t *testing.T) {
	offered := func(t *testing.T, s *Server, path string, ctx protocol.CodeActionContext) bool {
		t.Helper()
		return slices.ContainsFunc(codeActionsAt(t, s, path, spanOf(t, path, "package"), ctx), func(a protocol.CodeAction) bool {
			return a.Kind != nil && *a.Kind == protocol.CodeActionKindSourceFixAll
		})
	}
	invoked := protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindInvoked}
	source := protocol.CodeActionContext{Only: []protocol.CodeActionKind{"source"}}

	t.Run("in the full list and under source", func(t *testing.T) {
		s, root := newActionServer(t, fixAllFiles(), codeActionClient{})
		path := filepath.Join(root, "p", "p.go")
		if !offered(t, s, path, invoked) || !offered(t, s, path, source) {
			t.Error("not offered")
		}
		if offered(t, s, path, protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindAutomatic}) {
			t.Error("offered to a cursor move")
		}
	})
	t.Run("the analyzers setting is honoured", func(t *testing.T) {
		s, root := newActionServer(t, fixAllFiles(), codeActionClient{})
		path := filepath.Join(root, "p", "p.go")
		s.SetAnalyses(map[string]bool{"simplifyrange": false, "simplifyslice": false, "simplifycompositelit": false})
		if offered(t, s, path, onSave) {
			t.Error("offered with its analyzers off")
		}
	})
	t.Run("nothing to fix", func(t *testing.T) {
		s, root := newActionServer(t, map[string]string{"p/p.go": "package p\n"}, codeActionClient{})
		if offered(t, s, filepath.Join(root, "p", "p.go"), onSave) {
			t.Error("offered without a fix")
		}
	})
	t.Run("a package with errors", func(t *testing.T) {
		files := map[string]string{"p/p.go": strings.Replace(fixAllFixture, "func unused() {}", "func unused() { gone() }", 1)}
		s, root := newActionServer(t, files, codeActionClient{})
		if offered(t, s, filepath.Join(root, "p", "p.go"), onSave) {
			t.Error("offered on code that does not type-check")
		}
	})
}
