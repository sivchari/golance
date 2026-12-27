package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

var definitionModule = map[string]string{
	"go.mod": "module example.com/def\n\ngo 1.26\n",
	"a/a.go": `package a

import (
	"fmt"
	str "strings"

	"example.com/def/b"
)

const limit = 3

var total, Exported = limit, b.Value

// Outer embeds Inner and b.T.
type Outer struct {
	Inner
	*b.T
	list List[int]
	anon struct{ deep int }
}

// Do does.
func (o *Outer) Do() (n int, err error) {
loop:
	for i, v := range o.list.items {
		if i > limit {
			break loop
		}
		n += v + o.Field + o.anon.deep
	}
	switch x := any(o).(type) {
	case *Outer:
		x.Do()
	case error:
		return 0, x
	default:
		fmt.Println(x, str.ToUpper("a"), len(o.list.items))
	}
	o.list.Push(total)
	o.M()
	push := o.list.Push
	push(Sum(n, Exported))
	var s Shape = o
	_ = s.Area() + b.Value
	_ = Outer{Inner: Inner{Field: 1}, T: &b.T{Name: "n"}}
	_ = o.Name
	return n, nil
}
`,
	"a/other.go": `package a

// Shape has an area.
type Shape interface{ Area() int }

// Inner is embedded.
type Inner struct{ Field int }

// Area returns the area.
func (i Inner) Area() int { return i.Field }

// List is a generic list.
type List[T any] struct{ items []T }

// Push appends v.
func (l *List[T]) Push(v T) { l.items = append(l.items, v) }

// Sum adds a and b.
func Sum(a, b int) int { return a + b }
`,
	"b/b.go": `package b

// Value is a value.
var Value = 1

// T is embedded from another package.
type T struct{ Name string }

// M does.
func (*T) M() {}
`,
}

// definitionAt returns what definition answers at the offset of text, the
// content of path.
func definitionAt(t *testing.T, s *Server, path, text string, offset int) string {
	t.Helper()
	at := positionIn(text, offset)
	result, err := overUnsaved((*Server).handleDefinition)(s, context.Background(), mustMarshal(t, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     at,
		},
	}))
	if err != nil {
		return "error: " + err.Error()
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(b)
}

// positionIn returns the LSP position of offset in text, which is ASCII.
func positionIn(text string, offset int) protocol.Position {
	line, col := lineColForByteOffset([]byte(text), offset)
	return protocol.Position{Line: line - 1, Character: col - 1}
}

// TestDefinition_EditedFile_ReadsTheContentHeld covers a definition asked for
// where the file held differs from the saved one the index was built from in a
// way shifting lines cannot undo.
func TestDefinition_EditedFile_ReadsTheContentHeld(t *testing.T) {
	const saved = "package a\n\nfunc One() int { return 1 }\n\nfunc Two() int { return 2 }\n\nfunc F() int {\n\treturn One() + Two()\n}\n"
	s, paths := newIndexedServerOver(t, map[string]string{"go.mod": "module example.com/def\n\ngo 1.26\n", "a/a.go": saved})
	path := paths["a/a.go"]
	openFile(t, s, path)

	edited := strings.Replace(saved, "One() + Two()", "Two() + One()", 1)
	editDoc(t, s, path, 2, edited)

	got := definitionAt(t, s, path, edited, strings.Index(edited, "Two() + One"))
	if !strings.Contains(got, `"start":{"line":4,`) {
		t.Errorf("definition of Two = %s, want its declaration on line 4", got)
	}
}

// TestDefinition_TypesAnswerAsTheIndex asserts that wherever the types of an
// open file name a definition, it is the one the index names for the saved
// file, at every position. That is what lets the types answer ahead of the
// index, for a file edited or not.
func TestDefinition_TypesAnswerAsTheIndex(t *testing.T) {
	s, paths := newIndexedServerOver(t, definitionModule)
	path := paths["a/a.go"]
	openFile(t, s, path)
	text := definitionModule["a/a.go"]
	if _, err := s.workspace().engine.Get(context.Background(), path); err != nil {
		t.Fatalf("Get: %v", err)
	}

	answers := map[string]func(context.Context, uri.URI, protocol.Position) protocol.LocationSlice{
		"of a check": s.definitionFallback,
		"at hand":    s.knownDefinition,
	}
	for name, fromTypes := range answers {
		differing, answered := 0, 0
		for offset := range len(text) {
			at := positionIn(text, offset)
			locs := fromTypes(context.Background(), uri.File(path), at)
			if len(locs) == 0 {
				continue
			}
			answered++
			index, err := s.searchDefinition(context.Background(), &protocol.DefinitionParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
					Position:     at,
				},
			})
			if err != nil {
				t.Fatalf("searchDefinition: %v", err)
			}
			got, want := string(mustMarshalJSON(t, locs)), string(mustMarshalJSON(t, index))
			if got != want {
				differing++
				if differing <= 5 {
					t.Errorf("%s at %d:%d (%q) from types:\n%s\nfrom the index:\n%s", name, at.Line, at.Character, text[offset:min(offset+12, len(text))], got, want)
				}
			}
		}
		if differing > 0 || answered < 100 {
			t.Errorf("%s: %d of %d positions differ", name, differing, answered)
		}
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return b
}

// TestDefinition_EditedFile_AnswersFromTheLastCheck asserts that a place the
// edit cannot have changed is answered, at its new position, before the
// edited content was checked.
func TestDefinition_EditedFile_AnswersFromTheLastCheck(t *testing.T) {
	const saved = "package a\n\nfunc F() int {\n\treturn 1\n}\n\nfunc G() int {\n\treturn H()\n}\n\nfunc H() int { return 2 }\n"
	s, paths := newIndexedServerOver(t, map[string]string{"go.mod": "module example.com/def\n\ngo 1.26\n", "a/a.go": saved})
	path := paths["a/a.go"]
	openFile(t, s, path)
	ws := s.workspace()
	if _, err := ws.engine.Get(context.Background(), path); err != nil {
		t.Fatalf("Get: %v", err)
	}
	ws.engine.Stop()
	ws.engine.Wait()

	edited := strings.Replace(saved, "\treturn 1\n", "\tn := 1\n\treturn n\n", 1)
	editDoc(t, s, path, 2, edited)

	got := s.knownDefinition(context.Background(), uri.File(path), positionIn(edited, strings.Index(edited, "H()\n")))
	if len(got) != 1 || got[0].Range.Start.Line != 11 {
		t.Errorf("definition of H = %+v, want its declaration on line 11", got)
	}
}

// TestDefinition_FromTheLastCheckWaitsForNoIndex asserts that what the types
// tell is answered while the index is still being opened, the declaration in
// another package included.
func TestDefinition_FromTheLastCheckWaitsForNoIndex(t *testing.T) {
	const text = "package a\n\nimport \"strings\"\n\nfunc F() string {\n\treturn strings.ToUpper(g())\n}\n\nfunc g() string { return \"\" }\n"
	s, paths := newIndexedServerOver(t, map[string]string{"go.mod": "module example.com/def\n\ngo 1.26\n", "a/a.go": text})
	path := paths["a/a.go"]
	openFile(t, s, path)
	engine := s.workspace().engine
	if _, err := engine.Get(context.Background(), path); err != nil {
		t.Fatalf("Get: %v", err)
	}
	engine.Stop()
	engine.Wait()
	// As at a startup whose index is still being opened.
	s.idx.Store(nil)
	s.status.enter(indexOpening)
	defer s.status.arrived()

	for call, want := range map[string]string{"g()": "a.go", "ToUpper": "strings.go"} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		got := s.knownDefinition(ctx, uri.File(path), positionIn(text, strings.Index(text, call)))
		if ctx.Err() != nil || len(got) != 1 || filepath.Base(got[0].URI.FsPath()) != want {
			t.Errorf("definition of %s = %+v (ctx err %v), want it in %s", call, got, ctx.Err(), want)
		}
		cancel()
	}
}
