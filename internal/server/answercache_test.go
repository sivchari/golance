package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// endOf returns the position after the last line of text.
func endOf(text string) protocol.Position {
	var end protocol.Position
	for range strings.Lines(text) {
		end.Line++
	}
	return end
}

// askURLLinks asks s for the URL links of path the way a handler is asked.
func askURLLinks(s *Server, path string) func(context.Context, json.RawMessage) (any, error) {
	return func(context.Context, json.RawMessage) (any, error) {
		cp, text, ok := s.parsedPackage(path)
		if !ok {
			return nil, fmt.Errorf("server: %s is not parsed", path)
		}
		return s.urlLinks(cp, path, text), nil
	}
}

// An answer over unchanged content is the one computed before, one over
// changed content is computed again, and closing the document forgets both.
func TestServer_AnswerCache_KeptUntilTheContentChanges(t *testing.T) {
	s, snap, _ := newTestServer(t)
	path := snap.Packages["example.com/servermod/greet"].GoFiles[0]
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := "// See https://go.dev.\n//go:generate echo\n\n" + string(data)
	didOpenFile(t, s, path, text)

	document := protocol.TextDocumentIdentifier{URI: uri.File(path)}
	wholeFile := func() any {
		return &protocol.InlayHintParams{TextDocument: document, Range: protocol.Range{End: endOf(text)}}
	}
	fixed := func(params any) func() any { return func() any { return params } }
	requests := []struct {
		name   string
		handle func(context.Context, json.RawMessage) (any, error)
		params func() any
	}{
		{"semantic tokens", s.handleSemanticTokensFull, fixed(&protocol.SemanticTokensParams{TextDocument: document})},
		{"inlay hints", s.handleInlayHint, wholeFile},
		{"document symbols", s.handleDocumentSymbol, fixed(&protocol.DocumentSymbolParams{TextDocument: document})},
		{"folding ranges", s.handleFoldingRange, fixed(&protocol.FoldingRangeParams{TextDocument: document})},
		// Of the document links only the URLs are kept: where an import leads
		// depends on the workspace too.
		{"URL links", askURLLinks(s, path), fixed(nil)},
		{"code lenses", s.handleCodeLens, fixed(&protocol.CodeLensParams{TextDocument: document})},
	}
	ask := func() []any {
		t.Helper()
		out := make([]any, len(requests))
		for i, r := range requests {
			result, err := r.handle(context.Background(), mustMarshal(t, r.params()))
			if err != nil {
				t.Fatalf("%s: %v", r.name, err)
			}
			out[i] = result
		}
		return out
	}
	// Each result is a pointer or a slice, so this tells one from a copy.
	same := func(a, b any) bool { return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer() }
	encoded := func(v any) string {
		t.Helper()
		b, err := protocol.Marshal(v)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		return string(b)
	}

	first, second := ask(), ask()
	for i, r := range requests {
		if !same(first[i], second[i]) {
			t.Errorf("%s was computed again for unchanged content", r.name)
		}
	}

	text = "// Moved down.\n\n" + text + "\nfunc added() {\n\tv := 1\n\t_ = v\n}\n"
	didChangeFile(t, s, path, 2, text)
	third := ask()
	for i, r := range requests {
		if same(second[i], third[i]) || encoded(second[i]) == encoded(third[i]) {
			t.Errorf("%s after an edit = %s, the answer of the content before it", r.name, encoded(third[i]))
		}
	}
	if got := encoded(third[2]); !strings.Contains(got, `"added"`) {
		t.Errorf("document symbols after an edit = %s, want added", got)
	}

	if err := s.handleDidClose(context.Background(), mustMarshal(t, &protocol.DidCloseTextDocumentParams{TextDocument: document})); err != nil {
		t.Fatalf("didClose: %v", err)
	}
	if n, size := len(s.answers.docs), s.answers.bytes; n != 0 || size != 0 {
		t.Errorf("after closing: %d documents and %d bytes kept", n, size)
	}
	ask()
	if n := len(s.answers.docs); n != 0 {
		t.Errorf("answers kept for %d closed documents", n)
	}
}

func TestAnswerCache_Store_ForgetsTheLeastRecentlyUsedDocument(t *testing.T) {
	var c answerCache
	open := func(string) bool { return true }
	from := answerSource{text: []byte("x")}
	for _, path := range []string{"a", "b"} {
		c.store(path, answerSemanticTokens, &keptAnswer{from: from, result: path, size: maxAnswerBytes/2 - len(from.text)}, open)
	}
	if _, ok := c.load("a", answerSemanticTokens, &from); !ok {
		t.Fatal("a was not kept")
	}

	c.store("c", answerSemanticTokens, &keptAnswer{from: from, result: "c", size: 1}, open)

	for path, want := range map[string]bool{"a": true, "b": false, "c": true} {
		if _, ok := c.load(path, answerSemanticTokens, &from); ok != want {
			t.Errorf("%s kept = %v, want %v", path, ok, want)
		}
	}
	if c.bytes > maxAnswerBytes {
		t.Errorf("%d bytes kept, want at most %d", c.bytes, maxAnswerBytes)
	}
}
