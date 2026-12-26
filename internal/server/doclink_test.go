package server

import (
	"bytes"
	"context"
	"fmt"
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

// position returns "line,column" of the first occurrence of text in the file
// at path, as a doc link's target spells it.
func position(t *testing.T, path, before, text string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	i := bytes.Index(data, []byte(before+text))
	if i < 0 {
		t.Fatalf("%s does not contain %q", path, before+text)
	}
	upTo := data[:i+len(before)]
	return fmt.Sprintf("%d,%d", bytes.Count(upTo, []byte("\n"))+1, len(upTo)-bytes.LastIndexByte(upTo, '\n'))
}

// The doc links of a hovered comment point where gopls v0.24.0 points them.
func TestHandleHover_DocLinks(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/links\n\ngo 1.26\n")
	otherFile := writeModuleFile(t, root, "other/other.go", `// Package other is imported.
package other

// Thing refers to [Thing.Run], [Missing] and [strings.Cut].
type Thing struct{ N int }

// Run runs a [Thing].
func (Thing) Run() {}
`)
	const src = `package links

import (
	"strings"

	"example.com/links/other"
)

// Local is here.
type Local struct{ F int }

// Do does.
func (*Local) Do() {}

// Same links to [Local] and [Local.F].
func Same() {}

// Another links to [other.Thing], [strings.Builder] and [*strings.Builder].
func Another() {}

// Method links to [Local.Do], [other.Thing.Run], [strings.Builder.Write] and
// [Local.Nope].
func Method() {}

// Unresolved names [Nothing] and [nothing.Here].
func Unresolved() {}

// Brackets such as []byte, a[i], [1, 2], x [ y ] and map[string]int are no links.
func Brackets() {}

// Spelled links to [io.Reader], [encoding/json.Marshal] and [example.com/links/other.Thing].
func Spelled() {}

// Package links to [other].
func Package() {}

// Heading has one.
//
// # Title
//
// Text.
func Heading() {}

var (
	_ = strings.Cut
	_ other.Thing
	_ = Same
	_ = Another
	_ = Method
	_ = Unresolved
	_ = Brackets
	_ = Spelled
	_ = Package
	_ = Heading
)
`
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

	builder := filepath.Join(snap.Packages["strings"].Dir, "builder.go")
	link := func(path, before, text string) string {
		return "(file://" + filepath.ToSlash(path) + "#" + position(t, path, before, text) + ")"
	}
	for _, tt := range []struct {
		name  string
		ident string
		nth   int // occurrence of ident that is hovered
		want  []string
	}{
		{
			name: "same package", ident: "Same", nth: 2,
			want: []string{"[Local]" + link(file, "type ", "Local") + " and [Local.F]" + link(file, "struct{ ", "F int") + "."},
		},
		{
			name: "another package", ident: "Another", nth: 2,
			want: []string{
				"[other.Thing]" + link(otherFile, "type ", "Thing"),
				"[strings.Builder]" + link(builder, "type ", "Builder"),
				`[\*strings.Builder]` + link(builder, "type ", "Builder"),
			},
		},
		{
			name: "method", ident: "Method", nth: 2,
			want: []string{
				"[Local.Do]" + link(file, "func (*Local) ", "Do"),
				"[other.Thing.Run]" + link(otherFile, "func (Thing) ", "Run"),
				"[strings.Builder.Write]" + link(builder, "func (b *Builder) ", "Write("),
				"[Local.Nope]" + link(file, "type ", "Local"),
			},
		},
		{name: "unresolvable", ident: "Unresolved", nth: 2, want: []string{`Unresolved names \[Nothing] and \[nothing.Here].`}},
		{name: "not a link", ident: "Brackets", nth: 2, want: []string{`Brackets such as \[]byte, a\[i], \[1, 2], x \[ y ] and map\[string]int are no links.`}},
		{
			name: "spelled by path", ident: "Spelled", nth: 2,
			want: []string{
				"[io.Reader](https://pkg.go.dev/io#Reader)",
				"[encoding/json.Marshal](https://pkg.go.dev/encoding/json#Marshal)",
				"[example.com/links/other.Thing](https://pkg.go.dev/example.com/links/other#Thing)",
			},
		},
		{name: "heading without an anchor", ident: "Heading", nth: 2, want: []string{"### Title\n"}},
		{name: "package", ident: "Package", nth: 2, want: []string{"[other]" + link(file, "", `"example.com/links/other"`)}},
		{
			name: "in another package's doc", ident: "Thing", nth: 1,
			want: []string{
				"Thing refers to [Thing.Run]" + link(otherFile, "func (Thing) ", "Run") + `, \[Missing] and [strings.Cut](https://pkg.go.dev/strings#Cut).`,
			},
		},
		{
			name: "in a dependency's doc", ident: "Cut", nth: 1,
			want: []string{"Cut slices s around the first instance of sep"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := s.handleHover(context.Background(), mustMarshal(t, &protocol.HoverParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     identPositionIn(t, file, []byte(src), tt.ident, tt.nth),
				},
			}))
			if err != nil {
				t.Fatalf("handleHover: %v", err)
			}
			hover, ok := result.(*protocol.Hover)
			if !ok || hover == nil {
				t.Fatalf("handleHover = %#v, want a hover", result)
			}
			content, ok := hover.Contents.(*protocol.MarkupContent)
			if !ok {
				t.Fatalf("Contents = %#v, want markup", hover.Contents)
			}
			for _, want := range tt.want {
				if !strings.Contains(content.Value, want) {
					t.Errorf("hover = %q, want it to contain %q", content.Value, want)
				}
			}
		})
	}
}

func TestLinkURI_ModuleCachePath(t *testing.T) {
	for path, want := range map[string]string{
		"/mod/example.com/a@v1.2.3/a.go": "file:///mod/example.com/a@v1.2.3/a.go",
		"/a dir/a#b.go":                  "file:///a%20dir/a%23b.go",
	} {
		if got := linkURI(path); got != want {
			t.Errorf("linkURI(%q) = %q, want %q", path, got, want)
		}
	}
}
