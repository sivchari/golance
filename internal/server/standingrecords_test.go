package server

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestUnsavedDeclarations_ImportersAreCheckedWhenTheirRecordNoLongerStands
// changes what a declares without saving, and asks about what its importer
// b means by it. Each case has b, or a package b reads through, mean otherwise
// than the index recorded, but for the last two, whose answers move in a alone.
func TestUnsavedDeclarations_ImportersAreCheckedWhenTheirRecordNoLongerStands(t *testing.T) {
	// S has a Foo two embeddings deep, which one of T's own shadows.
	const shadowed = "type U struct{ Foo int }\n\ntype deeper struct{ U }\n\n"
	const methods = "package a\n\ntype X struct{}\nfunc (X) M() {}\n\ntype Y struct{}\nfunc (Y) M() {}\n\n"
	moved := [2]string{"package a\n\nfunc F() {}\n", "package a\n\n// one\nfunc G() {}\n\nfunc F() {}\n"}

	tests := []struct {
		name   string
		a      [2]string // a/a.go as indexed, then as held
		b      string
		closed bool              // leave b unopened
		also   map[string]string // further files of the module
		ask    func(*testing.T, *Server, protocol.TextDocumentPositionParams) protocol.LocationSlice
		// The identifier asked about is the occurrence-th ident in file, "a"
		// or "b".
		file, ident string
		occurrence  int
		want        []string
	}{
		{
			name: "a new return type changes a method call in an unopened importer",
			a: [2]string{
				methods + "func New() X { return X{} }\n",
				methods + "func New() Y { return Y{} }\n",
			},
			b:      "package b\n\nimport \"example.com/m/a\"\n\nfunc use() { a.New().M() }\n",
			closed: true,
			ask:    askReferences, file: "a", ident: "M", occurrence: 2,
			want: []string{"a/a.go:7: M() {}", "b/b.go:5: M() }"},
		},
		{
			name: "an embedded type gains a field",
			a:    [2]string{"package a\n\ntype T struct{}\n", "package a\n\ntype T struct{ Foo int }\n"},
			b:    "package b\n\nimport \"example.com/m/a\"\n\n" + shadowed + "type S struct {\n\ta.T\n\tdeeper\n}\n\nfunc use(s S) int { return s.Foo }\n",
			ask:  askReferences, file: "a", ident: "Foo", occurrence: 1,
			want: []string{"a/a.go:3: Foo int }", "b/b.go:14: Foo }"},
		},
		{
			name: "through a package between them",
			a:    [2]string{"package a\n\ntype T struct{}\n", "package a\n\ntype T struct{ Foo int }\n"},
			b:    "package b\n\nimport \"example.com/m/mid\"\n\nvar _ = mid.New().Foo\n",
			also: map[string]string{"mid/mid.go": "package mid\n\nimport \"example.com/m/a\"\n\n" + shadowed + "type S struct {\n\ta.T\n\tdeeper\n}\n\nfunc New() S { return S{} }\n"},
			ask:  askReferences, file: "a", ident: "Foo", occurrence: 1,
			want: []string{"a/a.go:3: Foo int }", "b/b.go:5: Foo"},
		},
		{
			// A conflict, which the checker resolves to the imported name.
			name: "a dot import gains a name",
			a:    [2]string{"package a\n\nfunc Used() {}\n", "package a\n\nfunc Used() {}\n\nfunc Extra() {}\n"},
			b:    "package b\n\nimport . \"example.com/m/a\"\n\nvar _ = Used\n\nfunc Extra() {}\n\nvar _ = Extra\n",
			ask:  askReferences, file: "a", ident: "Extra", occurrence: 1,
			want: []string{"a/a.go:5: Extra() {}", "b/b.go:9: Extra"},
		},
		{
			name: "an alias names another type",
			a: [2]string{
				"package a\n\ntype X struct{ Foo int }\n\ntype Y struct{ Foo int }\n\ntype A = X\n",
				"package a\n\ntype X struct{ Foo int }\n\ntype Y struct{ Foo int }\n\ntype A = Y\n",
			},
			b:   "package b\n\nimport \"example.com/m/a\"\n\nfunc use(v a.A) int { return v.Foo }\n",
			ask: askReferences, file: "a", ident: "Foo", occurrence: 2,
			want: []string{"a/a.go:5: Foo int }", "b/b.go:5: Foo }"},
		},
		{
			name: "an embedded interface gains a method",
			a: [2]string{
				"package a\n\ntype E interface{ M() }\n",
				"package a\n\ntype E interface {\n\tM()\n\tN()\n}\n",
			},
			b:   "package b\n\nimport \"example.com/m/a\"\n\ntype I interface{ a.E }\n\ntype only struct{}\n\nfunc (only) M() {}\n\ntype both struct{}\n\nfunc (both) M() {}\n\nfunc (both) N() {}\n",
			ask: askImplementation, file: "b", ident: "I", occurrence: 1,
			want: []string{"a/a.go:3: E interface {", "b/b.go:11: both struct{}"},
		},
		{
			name: "a constant has another value",
			a: [2]string{
				"package a\n\nconst N = 1\n\ntype I interface{ M([2]int) }\n",
				"package a\n\nconst N = 2\n\ntype I interface{ M([2]int) }\n",
			},
			b:   "package b\n\nimport \"example.com/m/a\"\n\ntype T struct{}\n\nfunc (T) M([a.N]int) {}\n",
			ask: askImplementation, file: "a", ident: "I", occurrence: 1,
			want: []string{"b/b.go:5: T struct{}"},
		},
		{
			name: "definition below added lines", a: moved,
			b:   "package b\n\nimport \"example.com/m/a\"\n\nvar _ = a.F\n",
			ask: askDefinition, file: "b", ident: "F", occurrence: 1,
			want: []string{"a/a.go:6: F() {}"},
		},
		{
			name: "references below added lines", a: moved,
			b:   "package b\n\nimport \"example.com/m/a\"\n\nvar _ = a.F\n",
			ask: askReferences, file: "a", ident: "F", occurrence: 1,
			want: []string{"a/a.go:6: F() {}", "b/b.go:5: F"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"go.mod": "module example.com/m\n\ngo 1.26\n", "a/a.go": tt.a[0], "b/b.go": tt.b}
			maps.Copy(files, tt.also)
			root := writeModule(t, files)
			s := newTestServerAtRoot(t, root)
			openFile(t, s, filepath.Join(root, "a", "a.go"))
			if !tt.closed {
				openFile(t, s, filepath.Join(root, "b", "b.go"))
			}
			if err := s.handleDidChange(context.Background(), mustMarshal(t, &protocol.DidChangeTextDocumentParams{
				TextDocument: protocol.VersionedTextDocumentIdentifier{
					TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(filepath.Join(root, "a", "a.go"))},
					Version:                2,
				},
				ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: tt.a[1]}},
			})); err != nil {
				t.Fatal(err)
			}

			asked := filepath.Join(root, tt.file, tt.file+".go")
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
