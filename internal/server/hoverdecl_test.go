package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
	protocol "go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// A declaring file that has not changed is not read again, which hover and
// signature help would otherwise do on every request.
func TestDeclarationAt_UnchangedFile(t *testing.T) {
	s, _, _ := newTestServer(t)
	dir := t.TempDir()
	writeModuleFile(t, dir, "a.go", "package a\n\nfunc F() {}\n")
	path := filepath.Join(dir, "a.go")
	site := declSite{file: path, line: 3, col: 6, name: "F"}
	if _, ok := s.declarationAt(site, map[string]parsedFile{}); !ok {
		t.Fatalf("declarationAt(%+v): ok = false, want true", site)
	}

	// Reading it now fails, while its size and modification time stay.
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	if _, ok := s.declarationAt(site, map[string]parsedFile{}); !ok {
		t.Error("declarationAt read the unchanged file again")
	}
}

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

	snap, err := graph.Load(graph.Options{Dir: root, Offline: true}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	relative := RelativeIndexPaths(root)
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: relative})); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	s.idx.Store(&indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)})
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
