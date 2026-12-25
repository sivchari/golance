package server

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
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
	// No check of another package finishes within a nanosecond.
	s, path := coldInlineSite(t, time.Nanosecond)
	inline, others := inlineOffered(t, s, path)
	if inline || !others {
		t.Fatalf("inline offered %v, other actions %v; want the list without inlining", inline, others)
	}
	// The check went on: a later request finds the package.
	s.calleeWait = time.Minute
	if inline, _ := inlineOffered(t, s, path); !inline {
		t.Error("inlining is not offered once the callee is checked")
	}
}

func TestHandleCodeAction_AskingForInliningWaitsForTheCallee(t *testing.T) {
	s, path := coldInlineSite(t, time.Nanosecond)
	if inline, _ := inlineOffered(t, s, path, "refactor.inline"); !inline {
		t.Error("a request for inlining did not wait for the callee")
	}
}
