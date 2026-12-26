package server

// This file records where golance answers differently from gopls v0.24.0 on
// purpose. Each test pins golance's answer and says why gopls' is not
// followed.

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const differenceDep = `// Package dep is a dependency.
package dep

// Get returns a map[string]int of names.
func Get() map[string]int { return nil }
`

const differenceMain = `package main

import (
	dep "example.com/dep"
)

func use() {
	if true {
		if true {
			// given is the input.
			given := dep.Get()
			_ = given
		}
	}
}

func value(n int) int {
	return n
}

func main() {}
`

const differenceExportTest = `package lib

// Exposed is for the external test.
func Exposed() {}
`

const differenceExternalTest = `package lib_test

import (
	"testing"

	"example.com/p/lib"
)

func TestPublic(t *testing.T) {
	t.Helper()
	lib.Public()
	lib.Exposed()
}
`

type differenceFixture struct {
	s              *Server
	main, external string
}

func newDifferenceFixture(t *testing.T) differenceFixture {
	t.Helper()
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/p\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n")
	writeModuleFile(t, root, "dep/go.mod", "module example.com/dep\n\ngo 1.26\n")
	writeModuleFile(t, root, "dep/dep.go", differenceDep)
	writeModuleFile(t, root, "lib/lib.go", "// Package lib is the library.\npackage lib\n\n// Public is public.\nfunc Public() {}\n")
	writeModuleFile(t, root, "lib/export_test.go", differenceExportTest)
	f := differenceFixture{
		external: writeModuleFile(t, root, "lib/lib_test.go", differenceExternalTest),
		main:     writeModuleFile(t, root, "main.go", differenceMain),
	}
	f.s = newTestServerAtRoot(t, root)
	openDoc(t, f.s, f.main, differenceMain)
	openDoc(t, f.s, f.external, differenceExternalTest)
	return f
}

// position is the position in file, whose content is src, where before ends.
func (f differenceFixture) position(t *testing.T, file, src, before string) protocol.TextDocumentPositionParams {
	t.Helper()
	i := strings.Index(src, before)
	if i < 0 {
		t.Fatalf("%s does not contain %q", file, before)
	}
	line, col := lineColForByteOffset([]byte(src), i+len(before))
	return protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
		Position:     protocol.Position{Line: line - 1, Character: col - 1},
	}
}

// TestGoplsDifference_Hover covers hover.
func TestGoplsDifference_Hover(t *testing.T) {
	f := newDifferenceFixture(t)

	tests := []struct {
		name         string
		file, src    string
		before, text string
		has, lacks   string
	}{
		{
			// gopls builds the link of a module replaced by a directory from
			// the directory, "pkg.go.dev/./dep@/...", which is no page.
			// golance links the module path.
			name: "link of a replaced module", file: f.main, src: differenceMain, before: "dep.", text: "Get",
			has: "(https://pkg.go.dev/example.com/dep#Get)", lacks: "pkg.go.dev/./",
		},
		{
			// gopls turns "map[string]" in a doc comment into a link to the
			// builtin package. Go's doc comment syntax makes no link of it.
			name: "map type in a doc comment", file: f.main, src: differenceMain, before: "dep.", text: "Get",
			has: "string", lacks: "pkg.go.dev/builtin",
		},
		{
			// gopls keeps the comment above a := only if it starts in one of
			// the first two columns, so nesting drops it. golance shows it at
			// any depth.
			name: "comment above a nested declaration", file: f.main, src: differenceMain, before: "_ = ", text: "given",
			has: "given is the input.",
		},
		{
			// gopls looks the Go version of a promoted method up under the
			// unexported type it is promoted from, and finds none. golance
			// finds it.
			name: "version of a promoted method", file: f.external, src: differenceExternalTest, before: "t.", text: "Helper",
			has: "Added in go1.9",
		},
		{
			// gopls omits the link of every symbol an external test uses from
			// a package that has tests of its own. golance links those the
			// package's page has.
			name: "link from an external test", file: f.external, src: differenceExternalTest, before: "lib.", text: "Public",
			has: "(https://pkg.go.dev/example.com/p/lib#Public)",
		},
		{
			name: "no link of what only a test declares", file: f.external, src: differenceExternalTest, before: "lib.", text: "Exposed",
			has: "Exposed", lacks: "pkg.go.dev",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hoverValue(t, f.s, tt.file, tt.src, tt.before, tt.text)
			if !strings.Contains(got, tt.has) {
				t.Errorf("hover = %q, want it to contain %q", got, tt.has)
			}
			if tt.lacks != "" && strings.Contains(got, tt.lacks) {
				t.Errorf("hover = %q, want it without %q", got, tt.lacks)
			}
		})
	}
}

// TestGoplsDifference_ImportAlias covers an import renamed to the package's
// own name. gopls highlights the whole quoted path for it on hover and a
// range that long from the alias on definition, which its source calls
// wrong. golance answers with the alias.
func TestGoplsDifference_ImportAlias(t *testing.T) {
	f := newDifferenceFixture(t)
	params := f.position(t, f.main, differenceMain, "given := ")
	want := protocol.Range{Start: protocol.Position{Line: 3, Character: 1}, End: protocol.Position{Line: 3, Character: 4}}

	result, err := f.s.handleDefinition(context.Background(), mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: params}))
	if err != nil {
		t.Fatalf("handleDefinition: %v", err)
	}
	if locs := mustLocationSlice(t, result); len(locs) != 1 || locs[0].Range != want {
		t.Errorf("definition = %+v, want the alias at %+v", locs, want)
	}

	result, err = f.s.handleHover(context.Background(), mustMarshal(t, &protocol.HoverParams{TextDocumentPositionParams: params}))
	if err != nil {
		t.Fatalf("handleHover: %v", err)
	}
	use := protocol.Range{Start: params.Position, End: protocol.Position{Line: params.Position.Line, Character: params.Position.Character + 3}}
	if hover, ok := result.(*protocol.Hover); !ok || hover.Range == nil || *hover.Range != use {
		t.Errorf("hover = %+v, want the range %+v", result, use)
	}
}

const embeddedErrorMain = `package main

type coded interface {
	error
	Code() int
}

type we struct{}

func (*we) Error() string { return "" }

func (*we) Code() int { return 0 }

type plain interface{ Error() string }

var (
	_ coded = (*we)(nil)
	_ plain = (*we)(nil)
)

func main() {}
`

// TestGoplsDifference_EmbeddedErrorImplementation covers implementation on the
// Error method of a type satisfying an interface that embeds error. gopls
// v0.24.0 fails the request ("stat : no such file or directory"), as
// error.Error has no file to locate. golance lists the interface methods that
// have one.
func TestGoplsDifference_EmbeddedErrorImplementation(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/p\n\ngo 1.26\n")
	file := writeModuleFile(t, root, "main.go", embeddedErrorMain)
	s := newTestServerAtRoot(t, root)
	openDoc(t, s, file, embeddedErrorMain)

	line, col := lineColForByteOffset([]byte(embeddedErrorMain), strings.Index(embeddedErrorMain, "Error() string { return"))
	result, err := s.handleImplementation(context.Background(), mustMarshal(t, &protocol.ImplementationParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     protocol.Position{Line: line - 1, Character: col - 1},
		},
	}))
	if err != nil {
		t.Fatalf("handleImplementation: %v", err)
	}
	var lines []uint32
	for _, loc := range implementationResultLocations(t, result) {
		if filepath.Base(loc.URI.FsPath()) == "main.go" {
			lines = append(lines, loc.Range.Start.Line)
		}
	}
	slices.Sort(lines)
	if want := []uint32{13}; !slices.Equal(lines, want) {
		t.Errorf("lines = %v, want %v", lines, want)
	}
}

// TestGoplsDifference_ReturnOperandHighlight covers a variable returned.
// gopls marks it Text, only because its control flow highlighting runs before
// its identifier highlighting. golance keeps the read kind.
func TestGoplsDifference_ReturnOperandHighlight(t *testing.T) {
	f := newDifferenceFixture(t)

	result, err := f.s.handleDocumentHighlight(context.Background(), mustMarshal(t, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: f.position(t, f.main, differenceMain, "return "),
	}))
	if err != nil {
		t.Fatalf("handleDocumentHighlight: %v", err)
	}
	highlights, ok := result.([]protocol.DocumentHighlight)
	if !ok || len(highlights) == 0 {
		t.Fatalf("handleDocumentHighlight result = %#v, want highlights", result)
	}
	last := highlights[len(highlights)-1]
	if last.Kind != protocol.DocumentHighlightKindRead {
		t.Errorf("kind of the returned n = %v, want Read", last.Kind)
	}
}
