package server

import (
	"strings"
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
)

// warnings returns the Warning-typed showMessage notifications written so far.
func (b *lockedBuffer) warnings(t *testing.T) []protocol.ShowMessageParams {
	t.Helper()
	var got []protocol.ShowMessageParams
	for _, m := range b.showMessages(t) {
		if m.Type == protocol.MessageTypeWarning {
			got = append(got, m)
		}
	}
	return got
}

// TestLoadWorkspaceAsync_UntidyGoModWarnsOnce pins issue #163's user-facing
// half: a snapshot that graph.Load could only produce through its temporary
// go.mod fallback loads the workspace and tells the user, exactly once.
func TestLoadWorkspaceAsync_UntidyGoModWarnsOnce(t *testing.T) {
	f := newLoadFixture(t, func(f *loadFailureFixture) {
		f.succeed.Store(true)
		f.untidy.Store(true)
	})

	// The load warns, if it does, before it installs the workspace.
	waitFor(t, "workspace to install", func() bool { return f.s.workspace() != nil })
	warnings := f.out.warnings(t)
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want exactly 1: %+v", len(warnings), warnings)
	}
	for _, want := range []string{"go.mod is not tidy", "temporary copy", "go mod tidy"} {
		if !strings.Contains(warnings[0].Message, want) {
			t.Errorf("warning %q does not contain %q", warnings[0].Message, want)
		}
	}
	for _, m := range f.out.showMessages(t) {
		if m.Type == protocol.MessageTypeError {
			t.Errorf("unexpected error message for a loadable workspace: %q", m.Message)
		}
	}
}

// TestLoadWorkspaceAsync_TidyGoModDoesNotWarn verifies an ordinary snapshot
// produces no warning at all.
func TestLoadWorkspaceAsync_TidyGoModDoesNotWarn(t *testing.T) {
	f := newLoadFixture(t, func(f *loadFailureFixture) { f.succeed.Store(true) })

	waitFor(t, "workspace to install", func() bool { return f.s.workspace() != nil })
	if w := f.out.warnings(t); len(w) != 0 {
		t.Fatalf("got warnings for a tidy module: %+v", w)
	}
}

// TestWarnIfUntidyGoMod_OncePerUntidyStretch verifies repeated untidy graph
// loads (every revalidateGraph pass) do not re-warn while go.mod stays
// untidy, and that a tidy snapshot re-arms the warning for the next time.
func TestWarnIfUntidyGoMod_OncePerUntidyStretch(t *testing.T) {
	f := newLoadFixture(t, func(f *loadFailureFixture) {
		f.succeed.Store(true)
		f.untidy.Store(true)
	})
	waitFor(t, "first warning", func() bool { return len(f.out.warnings(t)) == 1 })

	untidy := &graph.Snapshot{UsedTempModFile: true}
	tidy := &graph.Snapshot{}
	count := func() int { return len(f.out.warnings(t)) }

	// A warning is written before warnIfUntidyGoMod returns.
	f.s.warnIfUntidyGoMod(untidy)
	f.s.warnIfUntidyGoMod(untidy)
	if n := count(); n != 1 {
		t.Fatalf("still-untidy reloads produced %d warnings in total, want 1", n)
	}

	f.s.warnIfUntidyGoMod(tidy)
	f.s.warnIfUntidyGoMod(untidy)
	if n := count(); n != 2 {
		t.Fatalf("untidy again after being tidy made %d warnings in total, want 2", n)
	}
}
