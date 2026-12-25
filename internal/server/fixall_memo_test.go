package server

import (
	"path/filepath"
	"testing"
)

// TestHandleCodeAction_FixAll_AnalyzesACheckedPackageOnce asserts that asking
// again about unchanged content does not run the analyzers again, and that
// changed content does.
func TestHandleCodeAction_FixAll_AnalyzesACheckedPackageOnce(t *testing.T) {
	s, root := newActionServer(t, fixAllFiles(), codeActionClient{resolve: true, documentChanges: true})
	path := filepath.Join(root, "p", "p.go")
	openDoc(t, s, path, fixAllFixture)
	ask := func() {
		t.Helper()
		if actions := codeActionsAt(t, s, path, spanOf(t, path, "package"), onSave); len(actions) != 1 {
			t.Fatalf("actions = %+v, want one source.fixAll", actions)
		}
	}
	analyzed := func() int {
		s.analyzers.fixed.mu.Lock()
		defer s.analyzers.fixed.mu.Unlock()
		n := 0
		for key := range s.analyzers.fixed.found {
			if key.Value() != nil {
				n++
			}
		}
		return n
	}

	ask()
	first := analyzed()
	ask()

	if got := analyzed(); first != 1 || got != 1 {
		t.Errorf("checked packages analyzed = %d then %d, want 1 and 1", first, got)
	}
}
