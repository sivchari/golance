package server

import (
	"context"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestIndexDiagnostics_ValuesOfC pins that a package without an import of "C",
// which gets C's values from one that has it, shows its own mistakes only,
// closed and open.
func TestIndexDiagnostics_ValuesOfC(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	const use = `package use

import (
	"unsafe"

	"example.com/ws/bind"
)

type handle = struct{ Data unsafe.Pointer }

var V handle = bind.Make()

var W int = "one"
`
	w := newIndexedWorkspace(t, map[string]string{
		"bind/bind.go": `package bind

/*
struct handle { void *Data; };
*/
import "C"

// Make is a fixture function.
func Make() C.struct_handle { return C.struct_handle{} }
`,
		"use/use.go": use,
	})
	w.s.revalidateIndex(context.Background(), w.root)

	onlyMistake := func(state string) {
		t.Helper()
		if messages, _ := w.last(t, "use/use.go"); len(messages) != 1 || !containsMessage(messages, "as int value") {
			t.Errorf("%s: use/use.go shows %q, want its mistake only", state, messages)
		}
	}
	w.waitShown(t, "use/use.go", "as int value")
	onlyMistake("closed")

	_, before := w.raw(t, "use/use.go")
	params := mustMarshal(t, &protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: uri.File(w.paths["use/use.go"]), LanguageID: "go", Version: 1, Text: use,
	}})
	if err := w.s.handleDidOpen(context.Background(), params); err != nil {
		t.Fatalf("handleDidOpen: %v", err)
	}
	waitFor(t, "use/use.go to be published open", func() bool {
		_, n := w.raw(t, "use/use.go")
		return n > before
	})
	onlyMistake("open")
}
