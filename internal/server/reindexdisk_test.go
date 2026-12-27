package server

import (
	"context"
	"maps"
	"os"
	"testing"
	"testing/synctest"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/index"
)

// TestReindex_IndexHoldsSavedContent asserts that what is indexed is what is
// on disk, whatever the editor holds unsaved: queries map the index's
// positions from the saved file to the buffer, and importers read its export
// data long after an unsaved buffer is gone.
func TestReindex_IndexHoldsSavedContent(t *testing.T) {
	const (
		unsavedV = "package s\n\n// V is edited without saving.\nfunc V() {}\n\n// Unsaved only exists in the editor.\nfunc Unsaved() {}\n"
		unsavedA = "package a\n\nimport (\n\t\"time\"\n\n\t\"example.com/savemod/s\"\n)\n\n// Use takes both.\nfunc Use(s.U, time.Duration) {}\n\n// Unsaved only exists in the editor.\nfunc Unsaved() {}\n"
		savedS   = "package s\n\n// U is edited by the tests.\ntype U struct{ X, Y int }\n\n// Zero returns the zero U.\nfunc Zero() U { return U{} }\n"
	)
	module := maps.Clone(saveModule)
	module["s/v.go"] = "package s\n\n// V is edited without saving.\nfunc V() {}\n"

	for _, tt := range []struct {
		name string
		// reindex makes s reindex packages while some file is unsaved.
		reindex func(t *testing.T, s *Server, paths map[string]string)
	}{
		{
			name: "another file of the saved package is unsaved",
			reindex: func(t *testing.T, s *Server, paths map[string]string) {
				openFile(t, s, paths["s/v.go"])
				editDoc(t, s, paths["s/v.go"], 2, unsavedV)
				openFile(t, s, paths["s/s.go"])
				saveFile(t, s, paths["s/s.go"], savedS)
			},
		},
		{
			name: "a file of an importer of the saved package is unsaved",
			reindex: func(t *testing.T, s *Server, paths map[string]string) {
				openFile(t, s, paths["a/a.go"])
				editDoc(t, s, paths["a/a.go"], 2, unsavedA)
				openFile(t, s, paths["s/s.go"])
				saveFile(t, s, paths["s/s.go"], savedS)
			},
		},
		{
			name: "a file changed outside the editor is opened with an unsaved buffer",
			reindex: func(t *testing.T, s *Server, paths map[string]string) {
				path := paths["s/s.go"]
				if err := os.WriteFile(path, []byte(savedS), 0o600); err != nil {
					t.Fatalf("write %s: %v", path, err)
				}
				if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
					TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Version: 1, Text: savedS + "\n// Unsaved only exists in the editor.\nfunc Unsaved() {}\n"},
				})); err != nil {
					t.Fatalf("handleDidOpen: %v", err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, paths := newIndexedServerOver(t, module)
				tt.reindex(t, s, paths)
				synctest.Wait()

				ws := s.workspace()
				for _, pkgPath := range []string{"example.com/savemod/s", "example.com/savemod/a"} {
					changed, err := index.PackageChanged(context.Background(), ws.snap, s.idx.Load().db, pkgPath,
						index.DefaultToolchainFingerprint(), "", RelativeIndexPaths(ws.root))
					if err != nil {
						t.Fatalf("PackageChanged(%s): %v", pkgPath, err)
					}
					if changed {
						t.Errorf("index of %s differs from the files on disk", pkgPath)
					}
				}
			})
		})
	}
}

// saveFile saves text as path through the didChange and didSave handlers.
func saveFile(t *testing.T, s *Server, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	editDoc(t, s, path, 2, text)
	if err := s.handleDidSave(context.Background(), mustMarshal(t, &protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
	})); err != nil {
		t.Fatalf("handleDidSave: %v", err)
	}
}
