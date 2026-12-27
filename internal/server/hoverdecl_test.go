package server

import (
	"context"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	protocol "go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// What another package declares is shown as written there: a type with the
// comments on its fields, its doc rendered as markdown and its methods, a
// constant with its expression and a field with its tag.
func TestHandleHover_ForeignDeclarations(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/hov\n\ngo 1.26\n")
	writeModuleFile(t, root, "dep/dep.go", `package dep

// Thing is a [Limit]ed thing.
type Thing struct {
	// Name names it.
	Name string `+"`json:\"name\"`"+`
	age  int
}

// Limit bounds a Thing.
const Limit = 4 * 16

// Do does.
func (t *Thing) Do() {}
`)
	const src = "package hov\n\nimport alias \"example.com/hov/dep\"\n\nvar T alias.Thing\n\nvar (\n\t_ = alias.Limit\n\t_ = T.Name\n)\n"
	file := writeModuleFile(t, root, "a.go", src)

	s, _ := newIndexedServerAt(t, graph.Options{Dir: root, Offline: true})
	openDoc(t, s, file, src)

	for ident, wants := range map[string][]string{
		"Thing": {
			"type Thing struct {\n\t// Name names it.\n\tName string `json:\"name\"`\n\tage  int\n}",
			`Thing is a \[Limit]ed thing.`,
			"func (t *alias.Thing) Do()",
		},
		"Limit": {"const alias.Limit untyped int = 4 * 16 // 64"},
		"Name":  {"field Name string `json:\"name\"`"},
	} {
		result, err := s.handleHover(context.Background(), mustMarshal(t, &protocol.HoverParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     identPositionIn(t, file, []byte(src), ident, 1),
			},
		}))
		if err != nil {
			t.Fatalf("handleHover(%s): %v", ident, err)
		}
		hover, ok := result.(*protocol.Hover)
		if !ok || hover == nil {
			t.Fatalf("handleHover(%s) = %#v, want a hover", ident, result)
		}
		content, ok := hover.Contents.(*protocol.MarkupContent)
		if !ok {
			t.Fatalf("Contents = %#v, want markup", hover.Contents)
		}
		for _, want := range wants {
			if !strings.Contains(content.Value, want) {
				t.Errorf("hover on %s = %q, want it to contain %q", ident, content.Value, want)
			}
		}
	}
}
