package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Reading one file of a dependency must not change what hover and definition
// answer in another that imports it.
func TestDependencyFile_AfterItsImportWasRead(t *testing.T) {
	const (
		a = "package a\n\ntype Key struct{}\n\ntype Ctx interface{ Value() Key }\n"
		b = "package b\n\nimport \"example.com/dep/a\"\n\nfunc Wrap[T a.Ctx](t T) T { return t }\n"
		c = "package c\n\nimport (\n\t\"example.com/dep/a\"\n\t\"example.com/dep/b\"\n)\n\nfunc F(x a.Ctx) {\n\twrapped := b.Wrap(x)\n\twrapped.Value()\n}\n"
	)
	s, root := newActionServer(t, map[string]string{
		"go.mod":     "module example.com/a\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
		"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
		"dep/a/a.go": a,
		"dep/b/b.go": b,
		"dep/c/c.go": c,
		"p/p.go":     "package p\n\nimport _ \"example.com/dep/c\"\n",
	}, codeActionClient{})
	aFile, cFile := filepath.Join(root, "dep", "a", "a.go"), filepath.Join(root, "dep", "c", "c.go")

	hover := func(path, src, name string, occurrence int) string {
		t.Helper()
		h, err := s.handleHover(context.Background(), mustMarshal(t, &protocol.HoverParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
				Position:     identPositionIn(t, path, []byte(src), name, occurrence),
			},
		}))
		if err != nil {
			t.Fatalf("handleHover(%s): %v", name, err)
		}
		content, ok := h.(*protocol.Hover)
		if !ok {
			return ""
		}
		markup, ok := content.Contents.(*protocol.MarkupContent)
		if !ok {
			t.Fatalf("handleHover(%s): contents = %#v", name, content.Contents)
		}
		return markup.Value
	}

	openDoc(t, s, aFile, a)
	if got := hover(aFile, a, "Key", 1); !strings.Contains(got, "Key") {
		t.Fatalf("hover in a.go = %q", got)
	}
	openDoc(t, s, cFile, c)
	if got := hover(cFile, c, "wrapped", 1); !strings.Contains(got, "var wrapped a.Ctx") {
		t.Errorf("hover on wrapped = %q, want var wrapped a.Ctx", got)
	}
	locations := definitionAtFile(t, s, cFile, identPositionIn(t, cFile, []byte(c), "Value", 1))
	if len(locations) != 1 || locations[0].URI.FsPath() != aFile {
		t.Errorf("definition of wrapped.Value = %v, want one location in %s", locations, aFile)
	}
}
