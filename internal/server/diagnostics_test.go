package server

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rpc"
)

// TestNotifyDiagnostics_SetsVersionForOpenFile covers the second half of
// Finding 5's fix: a published textDocument/publishDiagnostics notification
// must carry the document's current version (LSP 3.15+) whenever the file
// is open, so a client can discard/reconcile an out-of-order publish
// against the version it currently has instead of trusting it blindly.
func TestNotifyDiagnostics_SetsVersionForOpenFile(t *testing.T) {
	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	file := filepath.Join(t.TempDir(), "a.go")
	s.overlay.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(file), Version: 7, Text: "package a\n"},
	})

	s.notifyDiagnostics(file, nil)

	written := out.String()
	if !strings.Contains(written, `"version":7`) {
		t.Fatalf("notifyDiagnostics(open file at version 7) did not publish version 7: %q", written)
	}
}

// TestNotifyDiagnostics_OmitsVersionForClosedFile verifies that a file with
// no tracked overlay (e.g. closed in the narrow window between
// publishDiagnostics deciding to notify it and this call — see
// notifyDiagnostics's doc) does not get a fabricated version.
func TestNotifyDiagnostics_OmitsVersionForClosedFile(t *testing.T) {
	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	file := filepath.Join(t.TempDir(), "a.go")

	s.notifyDiagnostics(file, nil)

	written := out.String()
	if strings.Contains(written, `"version"`) {
		t.Fatalf("notifyDiagnostics(never-opened file) published a version: %q", written)
	}
}

// TestRefreshInlayHints_SendsWorkspaceInlayHintRefresh verifies that
// refreshInlayHints sends a workspace/inlayHint/refresh request — the push
// that lets a client relying on it (rather than polling) learn its
// currently shown inlay hints are stale after a recheck publishes new
// results (see publishDiagnostics). No response is read back here, so ctx's
// short deadline (not refreshInlayHintsTimeout) is what makes the call
// return.
func TestRefreshInlayHints_SendsWorkspaceInlayHintRefresh(t *testing.T) {
	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s.refreshInlayHints(ctx)

	written := out.String()
	if !strings.Contains(written, `"method":"workspace/inlayHint/refresh"`) {
		t.Fatalf("refreshInlayHints did not send workspace/inlayHint/refresh: %q", written)
	}
}
