package server

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
)

const subsetMessage = "found in content since discarded"

// subsetOf returns a result published ahead of its unit's, with one error in
// each of files.
func subsetOf(files ...string) *check.Result {
	diags := make([]check.Diag, len(files))
	for i, f := range files {
		diags[i] = check.Diag{File: f, StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 2, Message: subsetMessage, Source: check.SourceCompiler}
	}
	return &check.Result{PkgPath: "example.com/ws/p", Dir: filepath.Dir(files[0]), Files: files, Diags: diags, Subset: true}
}

// TestPublishSubset_ClosedFileStaysTheIndexs asserts that a check of a file
// closed before it is published says nothing about the file, whose
// diagnostics the index has taken back.
func TestPublishSubset_ClosedFileStaysTheIndexs(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{"p/b.go": "package p\n\nvar Bad int = \"s\"\n"})
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "p/b.go", "cannot use")
	_, before := w.raw(t, "p/b.go")

	w.s.publishDiagnostics(subsetOf(w.paths["p/b.go"]))
	w.s.publishIndexDiagnostics()

	if got, after := w.raw(t, "p/b.go"); after != before {
		t.Errorf("p/b.go was published %d more times, last with %s", after-before, got)
	}
}

// TestPublishSubset_CloseDuringPublishWaits asserts that a file closed while
// its subset is being sent ends with what the index has of it.
func TestPublishSubset_CloseDuringPublishWaits(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{"p/b.go": "package p\n"})
	w.s.revalidateIndex(context.Background(), w.root)
	path := w.paths["p/b.go"]
	openFromDisk(t, w.s, path)
	engine := w.s.workspace().engine
	if _, err := engine.Get(context.Background(), path); err != nil {
		t.Fatalf("Get: %v", err)
	}
	engine.Stop()
	engine.Wait()
	w.s.bg.Wait()
	result := subsetOf(path)

	// Nothing reaches the client while the test holds its end.
	w.out.mu.Lock()
	unblock := sync.OnceFunc(w.out.mu.Unlock)
	var running sync.WaitGroup
	defer running.Wait()
	defer unblock()

	running.Go(func() { w.s.publishDiagnostics(result) })
	// Recorded just before it is sent.
	waitFor(t, "the subset to be on its way", func() bool {
		w.s.diagMu.Lock()
		defer w.s.diagMu.Unlock()
		return w.s.diagFiles[result.PkgPath][path]
	})
	params := mustMarshal(t, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
	})
	running.Go(func() {
		if err := w.s.handleDidClose(context.Background(), params); err != nil {
			t.Errorf("handleDidClose: %v", err)
		}
	})
	waitFor(t, "the close to begin", func() bool {
		_, _, _, open := w.s.overlay.Get(uri.File(path))
		return !open
	})
	unblock()
	running.Wait()
	w.s.bg.Wait()

	w.waitShown(t, "p/b.go", "")
	sent := w.out.publications(t)[path]
	if !slices.ContainsFunc(sent, func(messages []string) bool { return containsMessage(messages, subsetMessage) }) {
		t.Errorf("publications = %q, want the subset among them", sent)
	}
}
