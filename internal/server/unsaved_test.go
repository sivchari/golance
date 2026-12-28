package server

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// unsavedCase is what a case of TestUnsavedContent leaves the editor and the
// disk holding, and what it asks.
type unsavedCase struct {
	name string
	// buffer is a/a.go in the editor, "" for what was indexed.
	buffer string
	// disk is the files written since they were indexed, changed those of them
	// the server is told of.
	disk    map[string]string
	changed []string
	// stopped asks with no check left to come.
	stopped bool
	ask     func(*testing.T, *Server, protocol.TextDocumentPositionParams) protocol.LocationSlice
	// The identifier asked about is the occurrence-th ident in file.
	file, ident string
	occurrence  int
	// want is each answer's file, line and the text there, as held then.
	want []string
}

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
		// A method only a test file declares, used by the external test.
		"a/export_test.go": "package a\n\nfunc (Thing) Peek() {}\n",
		"a/peek_test.go":   "package a_test\n\nimport \"example.com/unsaved/a\"\n\nvar _ = a.Thing.Peek\n",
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

	edit := func(oldNew ...string) string {
		return strings.NewReplacer(oldNew...).Replace(a)
	}
	// Lines added and removed above the declarations asked about, and one
	// changed.
	moved := edit("package a\n", "package a\n\n// one\n// two\n", "}\n\nfunc First", "}\nfunc First",
		"func Use() int {", "// three\n// four\n// five\nfunc Use() int {", "p.Right + First()", "p.Right + First() // changed")
	tests := []unsavedCase{
		{
			name: "references after several edits", buffer: moved, ask: askReferences,
			file: "a/a.go", ident: "First", occurrence: 3,
			want: []string{
				"a/a.go:10: First() int { return 1 }",
				"a/a.go:12: First() + 1 }",
				"a/a.go:19: First() // changed",
			},
		},
		{
			name: "incoming calls after several edits", buffer: moved, ask: askIncomingCalls,
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{"a/a.go:12: First() + 1 }", "a/a.go:19: First() // changed"},
		},
		{
			name: "definition after several edits", buffer: moved, ask: askDefinition,
			file: "b/b.go", ident: "Second", occurrence: 1,
			want: []string{"a/a.go:12: Second() int { return First() + 1 }"},
		},
		{
			name: "references to a field below a new one", buffer: edit("\tRight int", "\tMiddle int\n\tRight int"), ask: askReferences,
			file: "a/a.go", ident: "Right", occurrence: 1,
			want: []string{"a/a.go:15: Right + First()", "a/a.go:6: Right int", "b/b.go:9: Right + a.Second()"},
		},
		{
			name: "an added use", buffer: edit("func Use() int {", "var _ = First\n\nfunc Use() int {"), ask: askReferences,
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{
				"a/a.go:10: First() + 1 }",
				"a/a.go:12: First",
				"a/a.go:16: First()",
				"a/a.go:8: First() int { return 1 }",
			},
		},
		{
			name: "a removed use", buffer: edit("p.Right + First()", "p.Right"), ask: askReferences,
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{"a/a.go:10: First() + 1 }", "a/a.go:8: First() int { return 1 }"},
		},
		{
			name:   "a use saved ahead of its declaration",
			buffer: edit("func Use() int {", "func Third() {}\n\nfunc Use() int {"), ask: askReferences,
			file: "a/a.go", ident: "Third", occurrence: 1,
			want: []string{"a/a.go:12: Third() {}", "c/c.go:5: Third"},
		},
		{
			name:   "implementations after a type is renamed",
			buffer: edit("type Square struct{}\n\nfunc (Square)", "type Circle struct{}\n\nfunc (Circle)"), ask: askImplementation,
			file: "a/a.go", ident: "Shape", occurrence: 1,
			want: []string{"a/a.go:21: Circle struct{}"},
		},
		{
			name:   "implementations of a method declared where it was embedded",
			buffer: edit("type Named interface {\n\tBase\n}", "type Named interface {\n\tName() string\n}"), ask: askImplementation,
			file: "a/a.go", ident: "Name", occurrence: 2,
			want: []string{"a/a.go:26: Name() string", `a/a.go:35: Name() string { return "" }`},
		},
		{
			name:   "definition of a method whose receiver was named",
			buffer: edit("func (Thing)", "func (thingWithALongName Thing)"), ask: askDefinition,
			file: "b/b.go", ident: "Name", occurrence: 1,
			want: []string{`a/a.go:35: Name() string { return "" }`},
		},
		{
			name: "definition right after a save", buffer: moved, disk: map[string]string{"a/a.go": moved}, ask: askDefinition,
			file: "b/b.go", ident: "Second", occurrence: 1,
			want: []string{"a/a.go:12: Second() int { return First() + 1 }"},
		},
		{
			name: "references right after a save", buffer: moved, disk: map[string]string{"a/a.go": moved}, ask: askReferences,
			file: "a/a.go", ident: "First", occurrence: 1,
			want: []string{
				"a/a.go:10: First() int { return 1 }",
				"a/a.go:12: First() + 1 }",
				"a/a.go:19: First() // changed",
			},
		},
		{
			name:    "definition right after a closed file was written",
			disk:    map[string]string{"d/d.go": "package d\n\n// one\n\n// two\nfunc  Closed() {}\n"},
			changed: []string{"d/d.go"}, ask: askDefinition,
			file: "b/b.go", ident: "Closed", occurrence: 1,
			want: []string{"d/d.go:6: Closed() {}"},
		},
		{
			name:   "definition of a declaration not saved yet",
			buffer: edit("func Use() int {", "func Third() {}\n\nfunc Use() int {"), ask: askDefinition,
			file: "c/c.go", ident: "Third", occurrence: 1,
			want: []string{"a/a.go:12: Third() {}"},
		},
		{
			name: "references to a method a test file declares", buffer: moved, ask: askReferences,
			file: "a/export_test.go", ident: "Peek", occurrence: 1,
			want: []string{"a/export_test.go:3: Peek() {}", "a/peek_test.go:5: Peek"},
		},
		{
			name:    "a package that cannot be checked",
			buffer:  edit("package a\n", "package a\n\n// never checked\n"),
			stopped: true, ask: askReferences,
			file: "b/b.go", ident: "Second", occurrence: 1,
			// What is recorded of a is at lines the buffer does not have.
			want: []string{"b/b.go:9: Second()"},
		},
	}
	version := int32(1)
	for _, tt := range tests {
		version++
		t.Run(tt.name, func(t *testing.T) {
			if err := s.handleDidChange(context.Background(), mustMarshal(t, &protocol.DidChangeTextDocumentParams{
				TextDocument: protocol.VersionedTextDocumentIdentifier{
					TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(opened)},
					Version:                version,
				},
				ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: cmp.Or(tt.buffer, a)}},
			})); err != nil {
				t.Fatal(err)
			}
			for name, content := range tt.disk {
				writeModuleFile(t, root, name, content)
				t.Cleanup(func() { writeModuleFile(t, root, name, files[name]) })
			}
			for _, name := range tt.changed {
				s.markChanged([]protocol.FileEvent{{URI: uri.File(filepath.Join(root, name)), Type: protocol.FileChangeTypeChanged}})
			}
			if tt.stopped {
				s.workspace().engine.Stop()
				s.workspace().engine.Wait()
			}

			asked := filepath.Join(root, tt.file)
			text, err := s.overlay.ReadFile(asked)
			if err != nil {
				t.Fatal(err)
			}
			got := answerLines(t, s, root, tt.ask(t, s, protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(asked)},
				Position:     identPositionIn(t, asked, text, tt.ident, tt.occurrence),
			}))
			if !slices.Equal(got, tt.want) {
				t.Errorf("answers about %s =\n%s\nwant\n%s", tt.ident, strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// TestDefinition_AfterDeclarationEdit_ChecksOnlyWhatItReads asks for a
// definition while open packages import an edited one: a query waits for no
// check of those its answer does not read.
func TestDefinition_AfterDeclarationEdit_ChecksOnlyWhatItReads(t *testing.T) {
	const importer = "\n\nimport \"example.com/lazy/a\"\n\nvar _ = a.First\n"
	files := map[string]string{
		"go.mod": "module example.com/lazy\n\ngo 1.26\n",
		"a/a.go": "package a\n\nfunc First() {}\n",
		"b/b.go": "package b" + importer,
		"c/c.go": "package c" + importer,
	}
	root := writeModule(t, files)
	s := newTestServerAtRoot(t, root)
	for _, name := range []string{"a/a.go", "b/b.go", "c/c.go"} {
		if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{URI: uri.File(filepath.Join(root, name)), Version: 1, Text: files[name]},
		})); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.handleDidChange(context.Background(), mustMarshal(t, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(filepath.Join(root, "a", "a.go"))},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{
			Text: "package a\n\nfunc Second() {}\n\nfunc First() {}\n",
		}},
	})); err != nil {
		t.Fatal(err)
	}

	asked := filepath.Join(root, "b", "b.go")
	got := answerLines(t, s, root, askDefinition(t, s, protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(asked)},
		Position:     identPositionIn(t, asked, []byte(files["b/b.go"]), "First", 1),
	}))
	if want := []string{"a/a.go:5: First() {}"}; !slices.Equal(got, want) {
		t.Errorf("definition of a.First = %q, want %q", got, want)
	}
	s.unsavedIdx.mu.Lock()
	defer s.unsavedIdx.mu.Unlock()
	for built := range s.unsavedIdx.built {
		if cp := built.Value(); cp != nil && cp.PkgPath() == "example.com/lazy/c" {
			t.Error("definition asked from b had c checked, which it reads nothing of")
		}
	}
}

// answerOf returns what handle answers params from the content s holds.
func answerOf[T any](t *testing.T, s *Server, handle sessionRequest, params any) T {
	t.Helper()
	result, err := overUnsaved(handle)(s, context.Background(), mustMarshal(t, params))
	answer, ok := result.(T)
	if err != nil || !ok {
		t.Fatalf("answer = %#v, %v, want a %T", result, err, answer)
	}
	return answer
}

func askDefinition(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) protocol.LocationSlice {
	t.Helper()
	return answerOf[protocol.LocationSlice](t, s, (*Server).handleDefinition, &protocol.DefinitionParams{TextDocumentPositionParams: at})
}

func askReferences(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) protocol.LocationSlice {
	t.Helper()
	return answerOf[protocol.LocationSlice](t, s, (*Server).handleReferences, &protocol.ReferenceParams{
		TextDocumentPositionParams: at, Context: protocol.ReferenceContext{IncludeDeclaration: true},
	})
}

func askImplementation(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) protocol.LocationSlice {
	t.Helper()
	return answerOf[protocol.LocationSlice](t, s, (*Server).handleImplementation, &protocol.ImplementationParams{TextDocumentPositionParams: at})
}

// askIncomingCalls returns where the callers of what is at at call it.
func askIncomingCalls(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) protocol.LocationSlice {
	t.Helper()
	items := answerOf[[]protocol.CallHierarchyItem](t, s, (*Server).handlePrepareCallHierarchy, &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: at})
	if len(items) != 1 {
		t.Fatalf("prepareCallHierarchy = %d items, want 1", len(items))
	}
	var sites protocol.LocationSlice
	calls := answerOf[[]protocol.CallHierarchyIncomingCall](t, s, (*Server).handleIncomingCalls, &protocol.CallHierarchyIncomingCallsParams{Item: items[0]})
	for i := range calls {
		for _, r := range calls[i].FromRanges {
			sites = append(sites, protocol.Location{URI: calls[i].From.URI, Range: r})
		}
	}
	return sites
}

// answerLines returns, sorted, the file under root, line and text of each of
// locs in the content s holds.
func answerLines(t *testing.T, s *Server, root string, locs protocol.LocationSlice) []string {
	t.Helper()
	var lines []string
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
		lines = append(lines, filepath.ToSlash(rel)+":"+strconv.Itoa(int(loc.Range.Start.Line)+1)+": "+from)
	}
	slices.Sort(lines)
	return lines
}
