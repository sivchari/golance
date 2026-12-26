package server

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const hoverParityLib = `// Package lib is the library.
package lib

// Base is embedded.
type Base struct {
	ID   int // identifies
	name string
}

// Hello greets.
func (b *Base) Hello() string { return b.name }

// Max returns the greater, see [Base].
func Max[T int | float64](a, b T) T { return max(a, b) }
`

const hoverParityMain = `// Command hp uses the library.
package main

import (
	"strings"

	"example.com/hp/lib"
)

// Server serves.
type Server struct {
	*lib.Base
	addr string // where
	Flag bool
}

// Alias is another name.
type Alias = Server

// Start starts, see [strings.Builder] and [Server].
func (s *Server) Start(n int) {}

func main() {
	var s Server
	_ = s.ID
	_ = s.Hello()
	var a Alias
	_ = a
	_ = lib.Max(1, 2)
	var b strings.Builder
	b.Grow(1)
	s.Start(1)
	// count counts.
	count := 1
	_ = count
}
`

// hoverParityPackage is the name the fixture's main package is hovered by.
const hoverParityPackage = "main"

type hoverFixture struct {
	s                  *Server
	file, lib, builder string
}

func newHoverFixture(t *testing.T) hoverFixture {
	t.Helper()
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/hp\n\ngo 1.26\n")
	f := hoverFixture{
		lib:  writeModuleFile(t, root, "lib/lib.go", hoverParityLib),
		file: writeModuleFile(t, root, "main.go", hoverParityMain),
	}
	f.s = newTestServerAtRoot(t, root)
	openDoc(t, f.s, f.file, hoverParityMain)
	f.builder = filepath.Join(f.s.workspace().snap.Packages["strings"].Dir, "builder.go")
	return f
}

// hover returns the hover on the identifier or text starting where before
// ends in main.go, "" for none.
func (f hoverFixture) hover(t *testing.T, before, text string) string {
	t.Helper()
	return hoverValue(t, f.s, f.file, hoverParityMain, before, text)
}

// hoverValue returns the markup of the hover s gives where before ends in
// file, whose content is src, "" for none.
func hoverValue(t *testing.T, s *Server, file, src, before, text string) string {
	t.Helper()
	i := strings.Index(src, before+text)
	if i < 0 {
		t.Fatalf("%s does not contain %q", file, before+text)
	}
	line, col := lineColForByteOffset([]byte(src), i+len(before))
	result, err := s.handleHover(context.Background(), mustMarshal(t, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     protocol.Position{Line: line - 1, Character: col - 1},
		},
	}))
	if err != nil {
		t.Fatalf("handleHover: %v", err)
	}
	if result == nil {
		return ""
	}
	hover, ok := result.(*protocol.Hover)
	if !ok {
		t.Fatalf("handleHover result = %T, want *protocol.Hover", result)
	}
	contents, ok := hover.Contents.(*protocol.MarkupContent)
	if !ok {
		t.Fatalf("hover contents = %T, want *protocol.MarkupContent", hover.Contents)
	}
	return contents.Value
}

// typeLink is the link of the type name declared in path.
func (f hoverFixture) typeLink(t *testing.T, path, name string) string {
	t.Helper()
	return "(" + linkURI(path) + "#" + position(t, path, "type ", name) + ")"
}

// Each want is what gopls v0.24.0 answers for the same position, byte for
// byte.
func TestHandleHover_AsGopls(t *testing.T) {
	f := newHoverFixture(t)

	const embedded = "```go\n// Embedded fields:\nID int // through Base \n```\n\n" +
		"```go\nfunc (b *lib.Base) Hello() string\nfunc (s *Server) Start(n int)\n```"
	for _, tt := range []struct {
		name, before, text string
		want               string
	}{
		{
			name: "package clause", before: "package ", text: hoverParityPackage,
			want: "```go\npackage main\n```\n\n---\n\nCommand hp uses the library.\n\n\n---\n\n - Package path: example.com/hp\n - Module: example.com/hp\n - Language version: go1.26",
		},
		{
			name: "import path", before: `"`, text: "example.com/hp/lib",
			want: "```go\npackage lib\n```\n\n---\n\nPackage lib is the library.\n",
		},
		{
			name: "package name", before: "*", text: "lib",
			want: "```go\npackage lib\n```\n\n---\n\nPackage lib is the library.\n\n\n---\n\n[`lib` on pkg.go.dev](https://pkg.go.dev/example.com/hp/lib)",
		},
		{
			name: "declared struct", before: "type ", text: "Server",
			want: "```go\ntype Server struct { // size=32 (0x20) (21% wasted)\n\t*lib.Base\n\taddr string // where\n\tFlag bool\n}\n```\n\n---\n\nServer serves.\n\n\n" +
				embedded + "\n\n---\n\n[`main.Server` on pkg.go.dev](https://pkg.go.dev/example.com/hp#Server)",
		},
		{
			name: "declared field", before: "\t", text: "addr",
			want: "```go\nfield addr string // size=16 (0x10), offset=8\n```\n\n---\n\nwhere\n",
		},
		{
			name: "promoted field", before: "s.", text: "ID",
			want: "```go\nfield ID int // through *lib.Base\n```\n\n---\n\nidentifies\n\n\n---\n\n[`(lib.Base).ID` on pkg.go.dev](https://pkg.go.dev/example.com/hp/lib#Base.ID)",
		},
		{
			name: "promoted method", before: "s.", text: "Hello",
			want: "```go\nfunc (b *lib.Base) Hello() string // through *lib.Base\n```\n\n---\n\nHello greets.\n\n\n---\n\n[`(lib.Base).Hello` on pkg.go.dev](https://pkg.go.dev/example.com/hp/lib#Base.Hello)",
		},
		{
			name: "alias", before: "type ", text: "Alias",
			want: "```go\ntype Alias = Server // size=32 (0x20) (21% wasted)\n\ntype Server struct {\n\t*lib.Base\n\taddr string // where\n\tFlag bool\n}\n```\n\n---\n\nAlias is another name.\n\n\n" +
				embedded + "\n\n---\n\n[`main.Alias` on pkg.go.dev](https://pkg.go.dev/example.com/hp#Alias)",
		},
		{
			name: "instantiated function", before: "lib.", text: "Max",
			want: "```go\nfunc lib.Max(a int, b int) int // func[T int | float64](a T, b T) T\n```\n\n---\n\nMax returns the greater, see [Base]" +
				f.typeLink(t, f.lib, "Base") + ".\n\n\n---\n\n[`lib.Max` on pkg.go.dev](https://pkg.go.dev/example.com/hp/lib#Max)",
		},
		{
			name: "standard library method", before: "b.", text: "Grow",
			want: "```go\nfunc (b *strings.Builder) Grow(n int)\n```\n\n---\n\nGrow grows b's capacity, if necessary, to guarantee space for another n bytes. After Grow(n), at least n bytes can be written to b without another allocation. If n is negative, Grow panics.\n\n\n---\n\nAdded in go1.10\n\n[`(strings.Builder).Grow` on pkg.go.dev](https://pkg.go.dev/strings#Builder.Grow)",
		},
		{
			name: "doc links", before: "s.", text: "Start",
			want: "```go\nfunc (s *Server) Start(n int)\n```\n\n---\n\nStart starts, see [strings.Builder]" + f.typeLink(t, f.builder, "Builder") +
				" and [Server]" + f.typeLink(t, f.file, "Server") + ".\n\n\n---\n\n[`(main.Server).Start` on pkg.go.dev](https://pkg.go.dev/example.com/hp#Server.Start)",
		},
		{
			name: "local variable", before: "_ = ", text: "count",
			want: "```go\nvar count int\n```\n\n---\n\ncount counts.\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := f.hover(t, tt.before, tt.text); got != tt.want {
				t.Errorf("hover =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

// Each want is what gopls v0.24.0 answers under the same settings.
func TestHandleHover_Settings(t *testing.T) {
	f := newHoverFixture(t)

	const (
		code    = "```go\nfunc (s *Server) Start(n int)\n```"
		page    = "https://pkg.go.dev/example.com/hp#Server.Start"
		synopis = "Start starts, see strings.Builder and \\[Server].\n"
	)
	links := "Start starts, see [strings.Builder]" + f.typeLink(t, f.builder, "Builder") +
		" and [Server]" + f.typeLink(t, f.file, "Server") + ".\n"
	defined := func(path, name string) string { return linkURI(path) + "#" + position(t, path, "type ", name) }

	for _, tt := range []struct {
		name    string
		format  protocol.MarkupKind
		options hoverOptions
		want    string
	}{
		{name: "links left out", options: hoverOptions{linksInHover: new(false)}, want: code + "\n\n---\n\n" + links},
		{
			name: "no link target", options: hoverOptions{linkTarget: new("")}, want: code + "\n\n---\n\n" + links,
		},
		{
			name: "another link target", options: hoverOptions{linkTarget: new("example.org")},
			want: code + "\n\n---\n\n" + links + "\n\n---\n\n[`(main.Server).Start` on example.org](https://example.org/example.com/hp#Server.Start)",
		},
		{
			name: "synopsis", options: hoverOptions{kind: new(hoverSynopsis)},
			want: code + "\n\n---\n\n" + synopis + "\n\n---\n\n[`(main.Server).Start` on pkg.go.dev](" + page + ")",
		},
		{name: "no documentation", options: hoverOptions{kind: new(hoverNoDocumentation)}, want: code},
		{name: "single line", options: hoverOptions{kind: new(hoverSingleLine)}, want: "func (s *Server) Start(n int)"},
		{
			name: "plaintext", format: protocol.MarkupKindPlainText,
			want: "func (s *Server) Start(n int)\nStart starts, see [strings.Builder] and [Server].\n\n[strings.Builder]: " +
				defined(f.builder, "Builder") + "\n[Server]: " + defined(f.file, "Server") + "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f.s.contentFormat.Store(&tt.format)
			f.s.setHoverOptions(tt.options)
			if got := f.hover(t, "s.", "Start"); got != tt.want {
				t.Errorf("hover =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestHandleHover_SingleLine(t *testing.T) {
	f := newHoverFixture(t)
	f.s.setHoverOptions(hoverOptions{kind: new(hoverSingleLine)})
	for _, tt := range []struct{ name, before, text, want string }{
		{"declared struct", "type ", "Server", "type Server struct{*lib.Base; addr string; Flag bool}"},
		{"generic function", "lib.", "Max", "func lib.Max[T int | float64](a T, b T) T"},
		{"promoted method", "s.", "Hello", "func (b *lib.Base) Hello() string // through *lib.Base"},
		{"package", "package ", hoverParityPackage, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := f.hover(t, tt.before, tt.text); got != tt.want {
				t.Errorf("hover = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClientContentFormat_Formats(t *testing.T) {
	hover := func(formats ...protocol.MarkupKind) protocol.InitializeParams {
		var p protocol.InitializeParams
		p.Capabilities.TextDocument = &protocol.TextDocumentClientCapabilities{
			Hover: &protocol.HoverClientCapabilities{ContentFormat: formats},
		}
		return p
	}
	for _, tt := range []struct {
		name   string
		params protocol.InitializeParams
		want   protocol.MarkupKind
	}{
		{"nothing declared", protocol.InitializeParams{}, ""},
		{"no formats", hover(), ""},
		{"markdown only", hover(protocol.MarkupKindMarkdown), protocol.MarkupKindMarkdown},
		{"markdown first", hover(protocol.MarkupKindMarkdown, protocol.MarkupKindPlainText), protocol.MarkupKindMarkdown},
		{"plaintext only", hover(protocol.MarkupKindPlainText), protocol.MarkupKindPlainText},
		{"plaintext first", hover(protocol.MarkupKindPlainText, protocol.MarkupKindMarkdown), protocol.MarkupKindPlainText},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := clientContentFormat(&tt.params); got != tt.want {
				t.Errorf("clientContentFormat = %q, want %q", got, tt.want)
			}
		})
	}
}

// Completion and signature documentation follow the hover format.
func TestDocumentation_ClientFormat(t *testing.T) {
	f := newHoverFixture(t)
	const doc = "Start starts, see [strings.Builder] and [Server].\n"
	const md = "Start starts, see [strings.Builder](https://pkg.go.dev/strings#Builder) and \\[Server].\n"
	i := strings.Index(hoverParityMain, "s.Start(") + len("s.Start(")
	line, col := lineColForByteOffset([]byte(hoverParityMain), i)

	for _, tt := range []struct {
		name       string
		format     protocol.MarkupKind
		signature  protocol.MarkupContent
		completion protocol.InlayHintTooltip
	}{
		{
			name: "markdown", format: protocol.MarkupKindMarkdown,
			signature:  protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: strings.TrimSuffix(md, "\n")},
			completion: &protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: md},
		},
		{
			name: "plaintext", format: protocol.MarkupKindPlainText,
			signature:  protocol.MarkupContent{Kind: protocol.MarkupKindPlainText, Value: doc},
			completion: protocol.String(doc),
		},
		{
			name:       "nothing declared",
			signature:  protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: strings.TrimSuffix(md, "\n")},
			completion: protocol.String(doc),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f.s.contentFormat.Store(&tt.format)
			result, err := f.s.handleSignatureHelp(context.Background(), mustMarshal(t, &protocol.SignatureHelpParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(f.file)},
					Position:     protocol.Position{Line: line - 1, Character: col - 1},
				},
			}))
			if err != nil {
				t.Fatalf("handleSignatureHelp: %v", err)
			}
			help, ok := result.(*protocol.SignatureHelp)
			if !ok || help == nil || len(help.Signatures) != 1 {
				t.Fatalf("signature help = %+v, want one signature", result)
			}
			got, ok := help.Signatures[0].Documentation.(*protocol.MarkupContent)
			if !ok || *got != tt.signature {
				t.Errorf("signature documentation = %+v, want %+v", help.Signatures[0].Documentation, tt.signature)
			}
			if got := f.s.completionDocumentation(doc); !reflect.DeepEqual(got, tt.completion) {
				t.Errorf("completion documentation = %#v, want %#v", got, tt.completion)
			}
		})
	}
}
