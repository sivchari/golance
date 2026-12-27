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

// coldInlineSite serves a call into a package nothing has checked yet, and
// waits wait for it when listing actions.
func coldInlineSite(t *testing.T, wait time.Duration) (s *Server, path string) {
	t.Helper()
	const src = "package p\n\nimport \"example.com/a/q\"\n\nfunc F() string { return q.Join(\"a\", \"b\") }\n"
	s, root := newActionServer(t, map[string]string{"p/p.go": src, "q/q.go": "package q\n\nfunc Join(a, b string) string { return a + b }\n"},
		codeActionClient{resolve: true, documentChanges: true})
	s.calleeWait = wait
	path = filepath.Join(root, "p", "p.go")
	openDoc(t, s, path, src)
	return s, path
}

func inlineOffered(t *testing.T, s *Server, path string, only ...protocol.CodeActionKind) (inline, others bool) {
	t.Helper()
	actions := codeActionsAt(t, s, path, spanOf(t, path, `q.Join("a", "b")`), protocol.CodeActionContext{Only: only})
	inline = slices.ContainsFunc(actions, func(a protocol.CodeAction) bool { return a.Title == "Inline call to Join" })
	return inline, len(actions) > 1 || len(actions) == 1 && !inline
}

func TestHandleCodeAction_AColdCalleeDoesNotHoldTheList(t *testing.T) {
	s, path := coldInlineSite(t, time.Nanosecond)
	// The callee cannot be had until it is released, so that a list made
	// before then did not wait for it, however fast the machine is.
	released := make(chan struct{})
	load := s.loadPackage
	s.loadPackage = func(ctx context.Context, ws *workspace, pkgPath string) (*check.CheckedPackage, error) {
		select {
		case <-released:
		case <-time.After(time.Minute): // a list that does wait fails below
		}
		return load(ctx, ws, pkgPath)
	}

	inline, others := inlineOffered(t, s, path)
	if inline || !others {
		t.Errorf("inline offered %v, other actions %v; want the list without inlining", inline, others)
	}
	// The check goes on: a later request finds the package.
	close(released)
	s.calleeWait = 0
	if inline, _ := inlineOffered(t, s, path); !inline {
		t.Error("inlining is not offered once the callee can be had")
	}
}

func TestHandleCodeAction_AskingForInliningWaitsForTheCallee(t *testing.T) {
	s, path := coldInlineSite(t, time.Nanosecond)
	if inline, _ := inlineOffered(t, s, path, "refactor.inline"); !inline {
		t.Error("a request for inlining did not wait for the callee")
	}
}
