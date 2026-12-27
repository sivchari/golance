package overlay

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func open(o *Overlay, u uri.URI, text string) {
	o.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: u, LanguageID: "go", Version: 1, Text: text,
	}})
}

func change(o *Overlay, u uri.URI, event protocol.TextDocumentContentChangeEvent) error {
	return o.DidChange(&protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: u},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{event},
	})
}

func TestReadFile_PrefersTheOpenDocument(t *testing.T) {
	o := New()
	path := filepath.Join(t.TempDir(), "a.go")
	u := uri.File(path)
	read := func(want string) {
		t.Helper()
		if got, err := o.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("ReadFile() = %q, %v, want %q", got, err, want)
		}
	}
	// Closing a document that was never opened is ignored.
	o.DidClose(&protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: u}})
	if _, err := o.ReadFile(path); err == nil {
		t.Error("ReadFile() of a file neither open nor on disk: error = nil")
	}
	if err := os.WriteFile(path, []byte("package disk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read("package disk\n")
	open(o, u, "package overlay\n")
	read("package overlay\n")
	o.DidClose(&protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: u}})
	if _, _, _, ok := o.Get(u); ok {
		t.Error("Get() ok = true after DidClose, want false")
	}
	read("package disk\n")
}

func TestDidChange(t *testing.T) {
	o := New()
	u := uri.File("/virtual/a.go")
	open(o, u, "hello world")

	err := change(o, u, &protocol.TextDocumentContentChangePartial{
		Range: protocol.Range{Start: protocol.Position{Character: 5}, End: protocol.Position{Character: 11}},
		Text:  ", Go",
	})
	if err != nil {
		t.Fatalf("DidChange() error = %v", err)
	}
	text, version, hash, ok := o.Get(u)
	if !ok || string(text) != "hello, Go" || version != 2 {
		t.Errorf("Get() = %q, version %d, %v, want %q, version 2, true", text, version, ok, "hello, Go")
	}
	if hash != sha256.Sum256([]byte("hello, Go")) {
		t.Error("hash is not that of the changed content")
	}

	// A failed change leaves no baseline to apply further ones to, so the
	// document is dropped rather than answering with stale content.
	err = change(o, u, &protocol.TextDocumentContentChangePartial{
		Range: protocol.Range{Start: protocol.Position{Line: 9}, End: protocol.Position{Line: 9}},
		Text:  "x",
	})
	if err == nil {
		t.Fatal("DidChange() of a line past the end: error = nil")
	}
	if _, _, _, ok := o.Get(u); ok {
		t.Error("Get() ok = true after a failed DidChange, want the document dropped")
	}

	err = change(o, u, &protocol.TextDocumentContentChangeWholeDocument{Text: "x"})
	if !errors.Is(err, ErrNotOpen) {
		t.Errorf("DidChange() of a document that is not open: error = %v, want ErrNotOpen", err)
	}
}

func TestDidSave(t *testing.T) {
	saved := "after"
	tests := []struct {
		name string
		text *string
		want string
	}{
		{name: "with text", text: &saved, want: "after"},
		{name: "without text", want: "before"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := New()
			u := uri.File("/virtual/a.go")
			open(o, u, "before")
			if err := o.DidSave(&protocol.DidSaveTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: u}, Text: tt.text}); err != nil {
				t.Fatalf("DidSave() error = %v", err)
			}
			if text, _, _, ok := o.Get(u); !ok || string(text) != tt.want {
				t.Errorf("Get() = %q, %v, want %q", text, ok, tt.want)
			}
		})
	}
}

func TestOpenFilesInDir(t *testing.T) {
	o := New()
	for _, path := range []string{"/virtual/pkg/a.go", "/virtual/pkg/b.go", "/virtual/other/c.go"} {
		open(o, uri.File(path), "package p\n")
	}
	got := o.OpenFilesInDir("/virtual/pkg")
	slices.Sort(got)
	if want := []string{"/virtual/pkg/a.go", "/virtual/pkg/b.go"}; !slices.Equal(got, want) {
		t.Errorf("OpenFilesInDir() = %v, want %v", got, want)
	}
	if got := o.OpenFilesInDir("/virtual/nothing-open-here"); len(got) != 0 {
		t.Errorf("OpenFilesInDir() = %v, want empty", got)
	}
}
