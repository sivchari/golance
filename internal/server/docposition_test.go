package server

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const docPositionSrc = `package doc

import "strings"

// Box is a box. See [Box.Put], [strings.Builder.Len], [strings], [error] and
// [error.Error]. Not [Box.Nothing].
type Box struct{}

// Put puts.
func (Box) Put() { strings.ToUpper("a") }
`

// A name of a doc link leads where gopls takes it, and only the name the
// position is on.
func TestHandleDefinitionAndHover_DocLinkName(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/doc\n\ngo 1.26\n")
	file := writeModuleFile(t, root, "doc.go", docPositionSrc)
	s := newTestServerAtRoot(t, root)
	openDoc(t, s, file, docPositionSrc)

	tests := []struct {
		name, at, target, hover string
	}{
		{name: "a type of the package", at: "[B|ox.Put]", target: "doc.go:7:6-9", hover: "type Box struct{}"},
		{name: "a method", at: "[Box.P|ut]", target: "doc.go:10:12-15", hover: "func (Box) Put()"},
		{name: "a package", at: "[s|trings]", target: "doc.go:3:8-17", hover: "package strings"},
		{name: "a member of another package", at: "[strings.Build|er.Len]", target: "builder.go", hover: "type Builder struct"},
		{name: "a predeclared type", at: "[err|or]", target: "builtin.go", hover: "pkg.go.dev/builtin#error"},
		{name: "the predeclared method", at: "[error.Err|or]", target: "builtin.go", hover: "func (error).Error() string"},
		{name: "a name that means nothing", at: "[Box.Not|hing]"},
		{name: "outside a link", at: "a b|ox"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			marked := strings.Index(tt.at, "|")
			offset := strings.Index(docPositionSrc, tt.at[:marked]+tt.at[marked+1:]) + marked
			line, col := lineColForByteOffset([]byte(docPositionSrc), offset)
			at := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     protocol.Position{Line: line - 1, Character: col - 1},
			}

			result, err := s.handleDefinition(context.Background(), mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: at}))
			if err != nil {
				t.Fatalf("handleDefinition: %v", err)
			}
			var got string
			if locs, ok := result.(protocol.LocationSlice); ok && len(locs) == 1 {
				r := locs[0].Range
				got = fmt.Sprintf("%s:%d:%d-%d", filepath.Base(locs[0].URI.FsPath()), r.Start.Line+1, r.Start.Character+1, r.End.Character+1)
			}
			// A file outside the module is named without its positions.
			if tt.target != "" && !strings.Contains(tt.target, ":") {
				got, _, _ = strings.Cut(got, ":")
			}
			if got != tt.target {
				t.Errorf("definition = %q, want %q", got, tt.target)
			}

			hover := hoverValue(t, s, file, docPositionSrc, docPositionSrc[:offset], "")
			if (tt.hover == "") != (hover == "") || !strings.Contains(hover, tt.hover) {
				t.Errorf("hover = %q, want one holding %q", hover, tt.hover)
			}
		})
	}
}
