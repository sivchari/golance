package server

import (
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Once a save that ends an implementation has been read, no query still finds
// it, whichever side of it was saved.
func TestHandleImplementation_AfterASaveForgetsWhatNoLongerImplements(t *testing.T) {
	module := map[string]string{
		"go.mod":    "module example.com/stale\n\ngo 1.26\n",
		"base/b.go": "package base\n\ntype I interface{ M() }\n",
		"impl/i.go": "package impl\n\ntype T struct{}\n\nfunc (T) M() {}\n",
		"use/u.go":  "package use\n\nimport \"example.com/stale/base\"\n\nfunc F(i base.I) { i.M() }\n",
	}
	implementations := func(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) int {
		return len(askImplementation(t, s, at))
	}
	related := func(of func(*testing.T, *Server, *protocol.TypeHierarchyItem) []protocol.TypeHierarchyItem) func(*testing.T, *Server, protocol.TextDocumentPositionParams) int {
		return func(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) int {
			items := answerOf[[]protocol.TypeHierarchyItem](t, s, (*Server).handlePrepareTypeHierarchy, &protocol.TypeHierarchyPrepareParams{TextDocumentPositionParams: at})
			if len(items) != 1 {
				t.Fatalf("prepareTypeHierarchy = %v, want one item", items)
			}
			return len(of(t, s, &items[0]))
		}
	}
	// Each finds one location while T implements I, at the name following
	// before in file.
	queries := []struct {
		name, file, before, ident string
		ask                       func(*testing.T, *Server, protocol.TextDocumentPositionParams) int
	}{
		{"implementations of I", "base/b.go", "type ", "I", implementations},
		{"implementations of I.M", "base/b.go", "interface{ ", "M", implementations},
		{"subtypes of I", "base/b.go", "type ", "I", related(subtypesOf)},
		{"implementations of T", "impl/i.go", "type ", "T", implementations},
		{"supertypes of T", "impl/i.go", "type ", "T", related(supertypesOf)},
		{"incoming calls of T.M", "impl/i.go", "func (T) ", "M", func(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) int {
			return len(askIncomingCalls(t, s, at))
		}},
	}
	tests := []struct {
		name, file, saved string
	}{
		{"the method's signature changes", "impl/i.go", "package impl\n\ntype T struct{}\n\nfunc (T) M(int) {}\n"},
		{"the method is removed", "impl/i.go", "package impl\n\ntype T struct{}\n"},
		{"the type is removed", "impl/i.go", "package impl\n"},
		{"the interface's method is renamed", "base/b.go", "package base\n\ntype I interface{ N() }\n"},
		{"the interface's method changes signature", "base/b.go", "package base\n\ntype I interface{ M(int) }\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, paths := newIndexedServerOver(t, module)
			at := func(file, before, ident string) protocol.TextDocumentPositionParams {
				return protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[file])},
					Position:     positionAfter(t, paths[file], before, ident),
				}
			}
			for _, q := range queries {
				if n := q.ask(t, s, at(q.file, q.before, q.ident)); n != 1 {
					t.Fatalf("%s before the save = %d, want 1", q.name, n)
				}
			}

			openFile(t, s, paths[tt.file])
			saveFile(t, s, paths[tt.file], tt.saved)
			waitFor(t, "the save to be read", func() bool { return len(s.status.paths()) == 0 })
			s.reindexWG.Wait()

			for _, q := range queries {
				if q.file == tt.file && !strings.Contains(tt.saved, q.before+q.ident) {
					continue // there is nothing left to ask at
				}
				if n := q.ask(t, s, at(q.file, q.before, q.ident)); n != 0 {
					t.Errorf("%s = %d, want none", q.name, n)
				}
			}
		})
	}
}
