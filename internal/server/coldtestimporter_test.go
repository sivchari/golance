package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/store"
)

// testUsingHello is a test of package q_test naming p.Hello.
const testUsingHello = `package q_test

import (
	"testing"

	"example.com/m/p"
)

func TestHello(t *testing.T) {
	if p.Hello() == "" {
		t.Fatal("no greeting")
	}
}
`

// Only the tests of q import p, so the answer given while the index is being
// built must include them as the index does.
func TestReferences_DuringIndexBuild_FromTestsOfAnotherPackage(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		user  string
	}{
		{
			name: "external test",
			files: map[string]string{
				"q/q.go":      "package q\n\n// Q is not about p.\nconst Q = 1\n",
				"q/x_test.go": testUsingHello,
			},
			user: "x_test.go",
		},
		{
			name:  "external test of a directory with nothing else",
			files: map[string]string{"q/x_test.go": testUsingHello},
			user:  "x_test.go",
		},
		{
			name: "in-package test",
			files: map[string]string{
				"q/q.go":      "package q\n\n// Q is not about p.\nconst Q = 1\n",
				"q/q_test.go": "package q\n\nimport \"example.com/m/p\"\n\nvar _ = p.Hello\n",
			},
			user: "q_test.go",
		},
		{
			name:  "in-package test of a directory with nothing else",
			files: map[string]string{"q/q_test.go": "package q\n\nimport \"example.com/m/p\"\n\nvar _ = p.Hello\n"},
			user:  "q_test.go",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			module := map[string]string{
				goModName: "module example.com/m\n\ngo 1.26\n",
				"p/p.go":  "package p\n\n// Hello greets.\nfunc «decl»Hello() string { return \"hello\" }\n\nvar greeting = Hello()\n",
			}
			for name, text := range tt.files {
				module[name] = text
			}
			files, marks := renameMarks(module)
			s, paths := newAnsweringServerOver(t, files)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			decl := marks["decl"]
			openDoc(t, s, paths[decl.file], files[decl.file])
			during, answered := s.coldReferences(ctx, uri.File(paths[decl.file]), decl.pos, false)

			root := s.workspace().root
			cas, err := store.OpenCAS(casDir(root))
			if err != nil {
				t.Fatalf("store.OpenCAS: %v", err)
			}
			dbPath := indexDBFile(root)
			if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
				t.Fatalf("mkdir index dir: %v", err)
			}
			buildTestIndexDB(t, s.workspace().snap, dbPath, cas)
			if s.openIndexAfterBuild(context.Background(), dbPath, nil, "", 0) {
				t.Fatal("openIndexAfterBuild locked = true, want false")
			}
			t.Cleanup(func() { _ = s.idx.Load().db.Close() })
			got, err := s.handleReferences(ctx, mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[decl.file])},
					Position:     decl.pos,
				},
			}))
			if err != nil {
				t.Fatalf("handleReferences: %v", err)
			}
			after, ok := got.(protocol.LocationSlice)
			if !ok || len(after) != 2 || filepath.Base(after[1].URI.FsPath()) != tt.user {
				t.Fatalf("handleReferences with the index = %v, want the uses in p and in %s", got, tt.user)
			}
			if !answered {
				t.Fatal("coldReferences left the name to the index, want an answer during the build")
			}
			if cold := s.toLSPLocations(ctx, during); !slices.Equal(cold, after) {
				t.Errorf("references during the build = %v, with the index %v", cold, after)
			}
		})
	}
}
