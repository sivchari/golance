package server

import (
	"context"
	"sync"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// changedByTool writes content to each file and tells the server as an editor
// watching the workspace does, as after a git checkout.
func (w *indexedWorkspace) changedByTool(t *testing.T, files map[string]string) {
	t.Helper()
	var changes []protocol.FileEvent
	for rel, content := range files {
		writeModuleFile(t, w.root, rel, content)
		changes = append(changes, protocol.FileEvent{URI: uri.File(w.paths[rel]), Type: protocol.FileChangeTypeChanged})
	}
	params := mustMarshal(t, &protocol.DidChangeWatchedFilesParams{Changes: changes})
	if err := w.s.handleDidChangeWatchedFiles(context.Background(), params); err != nil {
		t.Fatalf("handleDidChangeWatchedFiles: %v", err)
	}
}

// holdAfter makes a reindex wait once it has checked pkgPath, until release is
// called.
func (w *indexedWorkspace) holdAfter(t *testing.T, pkgPath string) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	w.s.indexDiags.onChecked = func(checked string) {
		if checked == pkgPath {
			<-gate
		}
	}
	return release
}

const (
	chainLib        = "package lib\n\nfunc V() int { return 0 }\n"
	chainLibChanged = "package lib\n\nfunc V() string { return \"\" }\n"
)

// chainWorkspace is a lib, a package near it and one that reaches it only
// through that.
func chainWorkspace() map[string]string {
	return map[string]string{
		"lib/lib.go":   chainLib,
		"near/near.go": "package near\n\nimport \"example.com/ws/lib\"\n\nvar N = lib.V()\n\nvar typed int = lib.V()\n",
		"far/far.go":   "package far\n\nimport \"example.com/ws/near\"\n\nvar F int = near.N\n",
	}
}

func TestIndexDiagnostics_PublishedAsChecked(t *testing.T) {
	w := newIndexedWorkspace(t, chainWorkspace())
	w.s.revalidateIndex(context.Background(), w.root)
	release := w.holdAfter(t, "example.com/ws/near")

	w.changedByTool(t, map[string]string{"lib/lib.go": chainLibChanged})
	w.waitShown(t, "near/near.go", "cannot use lib.V()")
	if got, ok := w.last(t, "far/far.go"); ok {
		t.Errorf("far/far.go = %q before it was checked", got)
	}

	release()
	w.waitShown(t, "far/far.go", "cannot use near.N")
}

// A change to two packages at once is never reported as a change to one.
func TestIndexDiagnostics_NoMixedState(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{
		"a/a.go":       "package a\n\nfunc V() int { return 0 }\n",
		"b/b.go":       "package b\n\nfunc V() int { return 0 }\n",
		"both/both.go": "package both\n\nimport (\n\t\"example.com/ws/a\"\n\t\"example.com/ws/b\"\n)\n\nvar X = a.V() + b.V()\n",
		"ua/ua.go":     "package ua\n\nimport \"example.com/ws/a\"\n\nvar U int = a.V()\n",
		"ub/ub.go":     "package ub\n\nimport \"example.com/ws/b\"\n\nvar U int = b.V()\n",
	})
	w.s.revalidateIndex(context.Background(), w.root)

	w.changedByTool(t, map[string]string{
		"a/a.go": "package a\n\nfunc V() string { return \"\" }\n",
		"b/b.go": "package b\n\nfunc V() string { return \"\" }\n",
	})
	w.waitShown(t, "ua/ua.go", "cannot use a.V()")
	w.waitShown(t, "ub/ub.go", "cannot use b.V()")
	if got, n := w.raw(t, "both/both.go"); n != 0 {
		t.Errorf("both/both.go was published %d times, last with %s; it is correct before and after", n, got)
	}
}

// An edit made while a save is being indexed is reported once that is done.
func TestClosedRecheck_EditDuringReindex(t *testing.T) {
	w := newRecheckWorkspace(t, crWorkspace())
	release := w.holdAfter(t, "example.com/ws/lib")

	const saved = crLib + "\nfunc Added() {}\n"
	writeModuleFile(t, w.root, "lib/lib.go", saved)
	w.edit(t, "lib/lib.go", 2, saved)
	params := mustMarshal(t, &protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(w.paths["lib/lib.go"])},
	})
	if err := w.s.handleDidSave(context.Background(), params); err != nil {
		t.Fatalf("handleDidSave: %v", err)
	}
	waitFor(t, "the reindex to hold lib's importers", w.s.reindexHolds)
	w.edit(t, "lib/lib.go", 3, crRenamed)
	w.waitRechecked(t)

	release()
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
}

// reindexHolds reports whether a reindex under way has yet to check a package.
func (s *Server) reindexHolds() bool {
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	return len(s.indexDiags.pending) > 0
}
