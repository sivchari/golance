package server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// The index numbers the lines of what is saved. With a buffer changed in several
// places, a query on it and what is answered in it keep to the buffer's lines.
func TestHandlers_UnsavedEditsInSeveralPlaces_KeepLines(t *testing.T) {
	const (
		saved = "package p\n\nfunc Above() {}\n\n// Deleted from\n// the buffer.\nfunc Target() {}\n\nfunc use() {\n\tTarget()\n}\n"
		// Lines added above and below Target, two deleted, and the line of
		// the query changed.
		buffer = "package p\n\n// Added\n// above.\n\nfunc Above() {}\n\nfunc Target() {}\n\n// Added\n// below.\n\nfunc use() {\n\tTarget() // changed\n}\n"
		q      = "package q\n\nimport \"example.com/m/p\"\n\nfunc use() { p.Target() }\n"
	)
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName: "module example.com/m\n\ngo 1.26\n",
		"p/p.go":  saved,
		"q/q.go":  q,
	})
	indexWorkspace(t, s)
	openDoc(t, s, paths["p/p.go"], buffer)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	at := func(name, text string, occurrence int) protocol.TextDocumentPositionParams {
		return protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[name])},
			Position:     identPositionIn(t, paths[name], []byte(text), "Target", occurrence),
		}
	}
	answers := func(method string, got any, err error, want ...string) {
		t.Helper()
		locs, ok := got.(protocol.LocationSlice)
		if err != nil || !ok {
			t.Fatalf("%s = %T, %v, want locations", method, got, err)
		}
		var lines []string
		for _, loc := range locs {
			lines = append(lines, fmt.Sprintf("%s:%d", filepath.Base(loc.URI.FsPath()), loc.Range.Start.Line+1))
		}
		slices.Sort(lines)
		if !slices.Equal(lines, want) {
			t.Errorf("%s = %v, want %v", method, lines, want)
		}
	}

	got, err := s.handleDefinition(ctx, mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: at("q/q.go", q, 1)}))
	answers("definition", got, err, "p.go:8")
	got, err = s.handleReferences(ctx, mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: at("p/p.go", buffer, 2),
		Context:                    protocol.ReferenceContext{IncludeDeclaration: true},
	}))
	answers("references", got, err, "p.go:14", "p.go:8", "q.go:5")
}

func TestDirtyLines(t *testing.T) {
	dir := t.TempDir()
	path := writeTempFile(t, dir, "a.go", "package p\n\nfunc A() {}\n")

	s := &Server{overlay: newTestOverlay()}

	if _, _, ok := s.dirtyLines(path); ok {
		t.Fatalf("dirtyLines: expected ok=false for a file that is not open")
	}

	openDoc(t, s, path, "package p\n\nfunc A() {}\n") // identical to disk
	if _, _, ok := s.dirtyLines(path); ok {
		t.Fatalf("dirtyLines: expected ok=false for an open file with no unsaved changes")
	}

	changeDoc(t, s, path, 2, "package p\n\n// edited\nfunc A() {}\n")
	saved, dirty, ok := s.dirtyLines(path)
	if !ok {
		t.Fatalf("dirtyLines: expected ok=true for a dirty file")
	}
	if string(saved) != "package p\n\nfunc A() {}\n" {
		t.Fatalf("dirtyLines saved = %q", saved)
	}
	if string(dirty) != "package p\n\n// edited\nfunc A() {}\n" {
		t.Fatalf("dirtyLines dirty = %q", dirty)
	}
}
