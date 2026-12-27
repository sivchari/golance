package server

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/check"
)

// What is offered must not depend on how long the package a call leads into
// takes to check.
func TestHandleCodeAction_TheListWaitsForTheCallee(t *testing.T) {
	const src = "package p\n\nimport \"example.com/a/q\"\n\nfunc F() string { return q.Join(\"a\", \"b\") }\n"
	s, root := newActionServer(t, map[string]string{"p/p.go": src, "q/q.go": "package q\n\nfunc Join(a, b string) string { return a + b }\n"},
		codeActionClient{resolve: true, documentChanges: true})
	path := filepath.Join(root, "p", "p.go")
	openDoc(t, s, path, src)
	load := s.loadPackage
	s.loadPackage = func(ctx context.Context, ws *workspace, pkgPath string) (*check.CheckedPackage, error) {
		// Slow enough that a list made without the package would be out first.
		<-time.After(200 * time.Millisecond)
		return load(ctx, ws, pkgPath)
	}

	actions := codeActionsAt(t, s, path, spanOf(t, path, `q.Join("a", "b")`), protocol.CodeActionContext{})

	if !slices.ContainsFunc(actions, func(a protocol.CodeAction) bool { return a.Title == "Inline call to Join" }) {
		t.Errorf("actions = %+v, want inlining the callee among them", actions)
	}
}
