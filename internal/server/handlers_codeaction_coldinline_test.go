package server

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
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
	at := spanOf(t, path, `q.Join("a", "b")`)
	// Both packages are checked before the bubble, which then starts no check
	// that goroutines outside it would share.
	codeActionsAt(t, s, path, at, protocol.CodeActionContext{})

	synctest.Test(t, func(t *testing.T) {
		load := s.loadPackage
		s.loadPackage = func(ctx context.Context, ws *workspace, pkgPath string) (*check.CheckedPackage, error) {
			// Any limit on the wait passes first, on the bubble's clock.
			time.Sleep(time.Hour)
			return load(ctx, ws, pkgPath)
		}

		actions := codeActionsAt(t, s, path, at, protocol.CodeActionContext{})

		if !slices.ContainsFunc(actions, func(a protocol.CodeAction) bool { return a.Title == "Inline call to Join" }) {
			t.Errorf("actions = %+v, want inlining the callee among them", actions)
		}
		// Lets a load the list gave up on end: the bubble may not end before it.
		time.Sleep(2 * time.Hour)
	})
}
