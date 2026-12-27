package server

import (
	"context"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
)

func TestHandleCodeAction_InlinesAStandardLibraryFunction(t *testing.T) {
	const src = "package p\n\nimport \"strings\"\n\nfunc F(s string) bool { return strings.Contains(s, \"a\") }\n"
	s, root := newActionServer(t, map[string]string{"p/p.go": src}, codeActionClient{resolve: true, documentChanges: true})
	s.calleeWait = 0
	path := filepath.Join(root, "p", "p.go")
	openDoc(t, s, path, src)

	actions := codeActionsAt(t, s, path, spanOf(t, path, `strings.Contains(s, "a")`),
		protocol.CodeActionContext{Only: []protocol.CodeActionKind{"refactor.inline"}})
	action := actionTitled(t, actions, "Inline call to Contains")
	resolved, err := resolveAction(s, &action)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	applyWorkspaceEdit(t, root, resolved.Edit)
}

func TestActionWorkspace_RecheckDependency(t *testing.T) {
	const src = "package p\n\nimport \"example.com/a/q\"\n\nfunc F() int { return q.One() }\n"
	s, _ := newActionServer(t, map[string]string{
		"p/p.go": src,
		"q/q.go": "package q\n\nfunc One() int { return 1 }\n",
		// Tests of a dependency may import what its users do not have.
		"q/q_test.go": "package q\n\nimport _ \"example.com/nowhere\"\n",
	}, codeActionClient{})
	ws := s.workspace()
	pkg, ok := ws.snap.Package("example.com/a/q")
	if !ok {
		t.Fatal("q is not in the graph")
	}
	w := &actionWorkspace{s: s, ws: ws}

	cp, err := w.recheckDependency(context.Background(), pkg.Dir)
	if err != nil {
		t.Fatalf("recheckDependency: %v", err)
	}
	if cp.PkgPath() != "example.com/a/q" || cp.Package().Scope().Lookup("One") == nil {
		t.Errorf("rechecked %q with errors %v", cp.PkgPath(), cp.TypeErrors())
	}
}
