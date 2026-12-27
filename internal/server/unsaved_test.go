package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestUnsavedContent asks about a module holding other content, in the editor
// or on disk, than what was indexed. The answers are those of gopls v0.24.0.
func TestUnsavedContent(t *testing.T) {
	const a = `package a

type Pair struct {
	Left  int
	Right int
}

func First() int { return 1 }

func Second() int { return First() + 1 }

func Use() int {
	var p Pair
	return p.Right + First()
}

type Shape interface {
	Area() int
}

type Square struct{}

func (Square) Area() int { return 1 }

type Base interface {
	Name() string
}

type Named interface {
	Base
}

type Thing struct{}

func (Thing) Name() string { return "" }
`
	const d = `package d

func Closed() {}
`
	files := map[string]string{
		"go.mod": "module example.com/unsaved\n\ngo 1.26\n",
		"a/a.go": a,
		"b/b.go": `package b

import (
	"example.com/unsaved/a"
	"example.com/unsaved/d"
)

func Sum(p a.Pair) int {
	return p.Right + a.Second()
}

var _ = a.Thing.Name

var _ = d.Closed
`,
		// c uses what a does not declare yet.
		"c/c.go": `package c

import "example.com/unsaved/a"

var _ = a.Third
`,
		"d/d.go": d,
	}
	root := writeModule(t, files)
	s := newTestServerAtRoot(t, root)
	opened := filepath.Join(root, "a", "a.go")
	// Through the handlers: a change also drops the checks that imported what
	// the file declared before it.
	if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(opened), Version: 1, Text: a},
	})); err != nil {
		t.Fatal(err)
	}
	change := func(t *testing.T, version int32, content string) {
		t.Helper()
		if err := s.handleDidChange(context.Background(), mustMarshal(t, &protocol.DidChangeTextDocumentParams{
			TextDocument: protocol.VersionedTextDocumentIdentifier{
				TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(opened)},
				Version:                version,
			},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: content}},
		})); err != nil {
			t.Fatal(err)
		}
	}

	edit := func(oldNew ...string) string {
		return strings.NewReplacer(oldNew...).Replace(a)
	}
	// Lines added and removed above the declarations asked about, and one
	// changed.
	moved := edit("package a\n", "package a\n\n// one\n// two\n", "}\n\nfunc First", "}\nfunc First",
		"func Use() int {", "// three\n// four\n// five\nfunc Use() int {", "p.Right + First()", "p.Right + First() // changed")
	type state int
	const (
		unsaved state = iota // the open document only
		saved                // the disk too, the index not yet
		written              // the disk of a file that is not open, the index not yet
	)
	tests := []struct {
		name string
		// content is what a/a.go holds, or, for written, d/d.go.
		content string
		state   state
		method  string
		// The identifier asked about is the occurrence-th ident in file.
		file, ident string
		occurrence  int
		// want is each answer's file, line and the text there, as held now.
		want []string
	}{
		{
			name: "references after several edits", content: moved, method: "references",
			file: "a/a.go", ident: "First", occurrence: 3,
			want: []string{
				"a/a.go:10: First() int { return 1 }",
				"a/a.go:12: First() + 1 }",
				"a/a.go:19: First() // changed",
			},
		},
		{
			name: "incoming calls after several edits", content: moved, method: "incomingCalls",
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{"a/a.go:12: First() + 1 }", "a/a.go:19: First() // changed"},
		},
		{
			name: "definition after several edits", content: moved, method: "definition",
			file: "b/b.go", ident: "Second", occurrence: 1,
			want: []string{"a/a.go:12: Second() int { return First() + 1 }"},
		},
		{
			name: "references to a field below a new one", content: edit("\tRight int", "\tMiddle int\n\tRight int"), method: "references",
			file: "a/a.go", ident: "Right", occurrence: 1,
			want: []string{"a/a.go:15: Right + First()", "a/a.go:6: Right int", "b/b.go:9: Right + a.Second()"},
		},
		{
			name: "an added use", content: edit("func Use() int {", "var _ = First\n\nfunc Use() int {"), method: "references",
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{
				"a/a.go:10: First() + 1 }",
				"a/a.go:12: First",
				"a/a.go:16: First()",
				"a/a.go:8: First() int { return 1 }",
			},
		},
		{
			name: "a removed use", content: edit("p.Right + First()", "p.Right"), method: "references",
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{"a/a.go:10: First() + 1 }", "a/a.go:8: First() int { return 1 }"},
		},
		{
			name:    "a use saved ahead of its declaration",
			content: edit("func Use() int {", "func Third() {}\n\nfunc Use() int {"), method: "references",
			file: "a/a.go", ident: "Third", occurrence: 1,
			want: []string{"a/a.go:12: Third() {}", "c/c.go:5: Third"},
		},
		{
			name:    "implementations after a type is renamed",
			content: edit("type Square struct{}\n\nfunc (Square)", "type Circle struct{}\n\nfunc (Circle)"), method: "implementation",
			file: "a/a.go", ident: "Shape", occurrence: 1,
			want: []string{"a/a.go:21: Circle struct{}"},
		},
		{
			name:    "implementations of a method declared where it was embedded",
			content: edit("type Named interface {\n\tBase\n}", "type Named interface {\n\tName() string\n}"), method: "implementation",
			file: "a/a.go", ident: "Name", occurrence: 2,
			want: []string{"a/a.go:26: Name() string", `a/a.go:35: Name() string { return "" }`},
		},
		{
			name:    "definition of a method whose receiver was named",
			content: edit("func (Thing)", "func (thingWithALongName Thing)"), method: "definition",
			file: "b/b.go", ident: "Name", occurrence: 1,
			want: []string{`a/a.go:35: Name() string { return "" }`},
		},
		{
			name: "definition right after a save", content: moved, state: saved, method: "definition",
			file: "b/b.go", ident: "Second", occurrence: 1,
			want: []string{"a/a.go:12: Second() int { return First() + 1 }"},
		},
		{
			name: "references right after a save", content: moved, state: saved, method: "references",
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{
				"a/a.go:10: First() int { return 1 }",
				"a/a.go:12: First() + 1 }",
				"a/a.go:19: First() // changed",
			},
		},
		{
			name:    "definition right after a closed file was written",
			content: "package d\n\n// one\n\n// two\nfunc  Closed() {}\n", state: written, method: "definition",
			file: "b/b.go", ident: "Closed", occurrence: 1,
			want: []string{"d/d.go:6: Closed() {}"},
		},
	}
	version := int32(1)
	for _, tt := range tests {
		version++
		t.Run(tt.name, func(t *testing.T) {
			write := func(path, content string) {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			switch tt.state {
			case unsaved:
				change(t, version, tt.content)
			case saved:
				change(t, version, tt.content)
				write(opened, tt.content)
				defer write(opened, a)
			case written:
				closed := filepath.Join(root, "d", "d.go")
				write(closed, tt.content)
				defer write(closed, d)
				s.markChanged([]protocol.FileEvent{{URI: uri.File(closed), Type: protocol.FileChangeTypeChanged}})
			}
			asked := filepath.Join(root, tt.file)
			text, err := s.overlay.ReadFile(asked)
			if err != nil {
				t.Fatal(err)
			}
			pos := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(asked)},
				Position:     identPositionIn(t, asked, text, tt.ident, tt.occurrence),
			}

			var (
				handle sessionRequest
				params any
			)
			switch tt.method {
			case "references":
				handle, params = (*Server).handleReferences, &protocol.ReferenceParams{
					TextDocumentPositionParams: pos, Context: protocol.ReferenceContext{IncludeDeclaration: true},
				}
			case "definition":
				handle, params = (*Server).handleDefinition, &protocol.DefinitionParams{TextDocumentPositionParams: pos}
			case "implementation":
				handle, params = (*Server).handleImplementation, &protocol.ImplementationParams{TextDocumentPositionParams: pos}
			case "incomingCalls":
				prepared, err := overUnsaved((*Server).handlePrepareCallHierarchy)(s, context.Background(),
					mustMarshal(t, &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: pos}))
				items, ok := prepared.([]protocol.CallHierarchyItem)
				if err != nil || !ok || len(items) != 1 {
					t.Fatalf("prepareCallHierarchy = %#v, %v", prepared, err)
				}
				handle, params = (*Server).handleIncomingCalls, &protocol.CallHierarchyIncomingCallsParams{Item: items[0]}
			}
			result, err := overUnsaved(handle)(s, context.Background(), mustMarshal(t, params))
			if err != nil {
				t.Fatalf("%s: %v", tt.method, err)
			}
			locs, ok := result.(protocol.LocationSlice)
			if calls, incoming := result.([]protocol.CallHierarchyIncomingCall); incoming {
				ok = true
				for _, call := range calls {
					for _, r := range call.FromRanges {
						locs = append(locs, protocol.Location{URI: call.From.URI, Range: r})
					}
				}
			}
			if !ok {
				t.Fatalf("%s: result = %#v, want locations", tt.method, result)
			}
			var got []string
			for _, loc := range locs {
				path := loc.URI.FsPath()
				held, err := s.overlay.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				rel, err := filepath.Rel(root, path)
				if err != nil {
					t.Fatal(err)
				}
				line := strings.Split(string(held), "\n")[loc.Range.Start.Line]
				// The test's lines are ASCII: a UTF-16 column is a byte's.
				from := line[min(int(loc.Range.Start.Character), len(line)):]
				got = append(got, filepath.ToSlash(rel)+":"+strconv.Itoa(int(loc.Range.Start.Line)+1)+": "+from)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("%s of %s =\n%s\nwant\n%s", tt.method, tt.ident, strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}
