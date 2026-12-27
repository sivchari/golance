package golance_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestE2E_DidChangeWatchedFilesPicksUpExternalChanges verifies that
// golance's own workspace/didChangeWatchedFiles handling (internal/server's
// watch.go/workspace.go) keeps a running session's facts index current when
// files change outside the editor entirely — the shape of a `git pull` or
// branch switch — without ever restarting the session. Two changes are made
// directly on disk (never through textDocument/didChange, so this cannot
// pass merely because of overlay/didSave handling), each followed by a
// synthetic workspace/didChangeWatchedFiles notification exactly as a
// real client's own file watcher would send:
//
//   - editing an existing, already-indexed file (reload=false: only the
//     facts index itself needs revalidating, not the import graph);
//   - adding a brand-new file to an existing package's directory
//     (reload=true: the import graph must be reloaded to even learn the
//     new file exists before the facts index can be revalidated against
//     it).
func TestE2E_DidChangeWatchedFilesPicksUpExternalChanges(t *testing.T) {
	skipUnlessE2E(t)

	root, locs := writeE2EModule(t)
	callerFile := writeE2EFile(t, root, "caller/caller.go", e2eCallerSrc)
	c := startClient(t, root)
	c.initialize(t, root)
	c.openFile(t, locs.appFile)
	c.waitForIndexReady(t)

	t.Run("existing_file_edited_externally", func(t *testing.T) {
		checkE2EExternalEditToKnownFile(t, c, &locs, callerFile)
	})

	t.Run("new_file_added_to_known_package", func(t *testing.T) {
		checkE2ENewFileInKnownPackage(t, c, &locs, callerFile)
	})
}

// checkE2EExternalEditToKnownFile rewrites two files on disk (outside any
// editor buffer), one adding a function and one calling it, notifies the
// server as a real client's file watcher would, and waits for the call to be
// among the function's references — proof the facts index was rebuilt for
// content the server never saw through textDocument/didChange or didSave.
func checkE2EExternalEditToKnownFile(t *testing.T, c *lspClient, locs *e2eLocs, callerFile string) {
	t.Helper()
	edited := strings.Replace(locs.utilSrc, "func Sum(a, b int) int {\n\treturn a + b\n}\n",
		"func Sum(a, b int) int {\n\treturn a + b\n}\n\n// Diff subtracts two ints.\nfunc Diff(a, b int) int {\n\treturn a - b\n}\n", 1)
	if edited == locs.utilSrc {
		t.Fatal("test setup: replacement did not match locs.utilSrc")
	}
	if err := os.WriteFile(locs.utilFile, []byte(edited), 0o600); err != nil {
		t.Fatalf("externally edit %s: %v", locs.utilFile, err)
	}
	callerSrc := strings.Replace(e2eCallerSrc, "util.Sum(3, 4)", "util.Diff(3, 4)", 1)
	if err := os.WriteFile(callerFile, []byte(callerSrc), 0o600); err != nil {
		t.Fatalf("externally edit %s: %v", callerFile, err)
	}

	notifyWatchedFileChanged(t, c, locs.utilFile, protocol.FileChangeTypeChanged)
	notifyWatchedFileChanged(t, c, callerFile, protocol.FileChangeTypeChanged)
	waitForReference(t, c, locs.utilFile, mustPos(t, edited, "func Diff", "Diff"),
		callerFile, mustRange(t, callerSrc, "util.Diff(", "Diff"))
}

// checkE2ENewFileInKnownPackage adds a brand-new file to lib/util's
// directory (already a known package, but this exact file is not) along with
// a call into it, and waits for that call to be among the new function's
// references — proof the import graph itself was reloaded (a new file in an
// existing package changes that package's GoFiles list, which only a fresh
// `go list` can discover) and the facts index rebuilt against the result.
func checkE2ENewFileInKnownPackage(t *testing.T, c *lspClient, locs *e2eLocs, callerFile string) {
	t.Helper()
	newFile := filepath.Join(filepath.Dir(locs.utilFile), "util_extra.go")
	const src = `package util

// Triple triples an int.
func Triple(n int) int {
	return n * 3
}
`
	if err := os.WriteFile(newFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write %s: %v", newFile, err)
	}
	callerSrc := strings.Replace(e2eCallerSrc, "util.Sum(3, 4)", "util.Triple(4)", 1)
	if err := os.WriteFile(callerFile, []byte(callerSrc), 0o600); err != nil {
		t.Fatalf("externally edit %s: %v", callerFile, err)
	}

	notifyWatchedFileChanged(t, c, newFile, protocol.FileChangeTypeCreated)
	notifyWatchedFileChanged(t, c, callerFile, protocol.FileChangeTypeChanged)
	waitForReference(t, c, newFile, mustPos(t, src, "func Triple", "Triple"),
		callerFile, mustRange(t, callerSrc, "util.Triple(", "Triple"))
}

// notifyWatchedFileChanged sends workspace/didChangeWatchedFiles for a
// single file, as a real client's file watcher would after a change made
// outside the editor.
func notifyWatchedFileChanged(t *testing.T, c *lspClient, path string, kind protocol.FileChangeType) {
	t.Helper()
	c.notify(t, protocol.MethodWorkspaceDidChangeWatchedFiles, &protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{URI: uri.File(path), Type: kind}},
	})
}
