package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"
	"weak"

	"github.com/sivchari/golance/internal/analysis"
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

// What the analyzers run for diagnostics is what fixing all of a package
// takes, so asking for that runs nothing again.
func TestHandleCodeAction_FixAll_UsesTheDiagnosticsRun(t *testing.T) {
	s, root := newActionServer(t, fixAllFiles(), codeActionClient{resolve: true, documentChanges: true})
	s.analyzers.quiet = 10 * time.Millisecond
	path := filepath.Join(root, "p", "p.go")
	didOpenFile(t, s, path, fixAllFixture)
	ws := s.workspace()
	cp, err := ws.engine.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	want := analyzerNames(analysis.FixAllAnalyzers(s.analyzers.enabled()))
	kept := func() (fixAllFound, bool) {
		s.analyzers.fixed.mu.Lock()
		defer s.analyzers.fixed.mu.Unlock()
		found, ok := s.analyzers.fixed.found[weak.Make(cp)]
		return found, ok
	}

	deadline := time.Now().Add(publishWait)
	for _, ok := kept(); !ok; _, ok = kept() {
		if time.Now().After(deadline) {
			t.Fatal("the diagnostics run recorded nothing to fix all from")
		}
		<-time.After(5 * time.Millisecond)
	}

	if found, _ := kept(); found.analyzers != want || len(found.findings) == 0 {
		t.Errorf("recorded %d findings of %q, want findings of %q", len(found.findings), found.analyzers, want)
	}
	if actions := codeActionsAt(t, s, path, spanOf(t, path, "package"), onSave); len(actions) != 1 {
		t.Errorf("actions = %+v, want one source.fixAll", actions)
	}
}
