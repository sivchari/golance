package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/store"
)

const (
	shiftA = "example.com/shift/a"
	shiftB = "example.com/shift/b"
	shiftC = "example.com/shift/c"

	shiftBefore = `package a

// First returns one.
func First() int {
	return 1
}

// T has a method declared after First.
type T struct{}

// Later returns two.
func (T) Later() int { return 2 }
`
	// A longer body of First moves T and Later down.
	shiftAfter = `package a

// First returns one.
func First() int {
	n := 0
	n++
	return n
}

// T has a method declared after First.
type T struct{}

// Later returns two.
func (T) Later() int { return 2 }
`
)

// shiftSite is c's use of a's Later, reached through b, in an indexed module
// whose a.go a test edits.
type shiftSite struct {
	s            *Server
	aFile, cFile string
	at           protocol.TextDocumentPositionParams
}

func newShiftSite(t *testing.T) *shiftSite {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	for name, content := range map[string]string{
		"go.mod": "module example.com/shift\n\ngo 1.26\n",
		"a/a.go": shiftBefore,
		"b/b.go": "package b\n\nimport \"example.com/shift/a\"\n\n// Make returns an a.T.\nfunc Make() a.T { return a.T{} }\n",
		"c/c.go": "package c\n\nimport \"example.com/shift/b\"\n\n// Use calls a method of a through b.\nfunc Use() int { return b.Make().Later() }\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
	}
	s, _ := newRootExportTestServerAt(t, root)
	t.Cleanup(s.watch.Stop)

	site := &shiftSite{s: s, aFile: filepath.Join(root, "a", "a.go"), cFile: filepath.Join(root, "c", "c.go")}
	text, err := os.ReadFile(filepath.Clean(site.cFile))
	if err != nil {
		t.Fatalf("read c.go: %v", err)
	}
	openDoc(t, s, site.cFile, string(text))
	site.at = protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(site.cFile)},
		Position:     identPositionIn(t, site.cFile, text, "Later", 1),
	}
	return site
}

// laterLine returns the line, from zero, that Later is declared on in source.
func (site *shiftSite) laterLine(t *testing.T, source string) uint32 {
	t.Helper()
	return identPositionIn(t, site.aFile, []byte(source), "Later", 1).Line
}

// declares reports whether one of locs is on line of a.go.
func (site *shiftSite) declares(locs []protocol.Location, line uint32) bool {
	return slices.ContainsFunc(locs, func(l protocol.Location) bool {
		return l.URI.FsPath() == site.aFile && l.Range.Start.Line == line
	})
}

// records returns the keys of what the index holds for a, b and c.
func (site *shiftSite) records(t *testing.T) (a, b, c uint64) {
	t.Helper()
	var keys [3]uint64
	for i, pkgPath := range []string{shiftA, shiftB, shiftC} {
		ptr, err := site.s.idx.Load().db.GetUnit(context.Background(), store.Hash(pkgPath))
		if err != nil {
			t.Fatalf("GetUnit(%s): %v", pkgPath, err)
		}
		keys[i] = ptr.BlobKey
	}
	return keys[0], keys[1], keys[2]
}

func (site *shiftSite) definition(t *testing.T, line uint32) {
	t.Helper()
	result, err := site.s.handleDefinition(context.Background(), mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: site.at}))
	if err != nil {
		t.Fatalf("handleDefinition: %v", err)
	}
	if locs, ok := result.(protocol.LocationSlice); !ok || !site.declares(locs, line) {
		t.Errorf("definition = %#v, want line %d of a.go", result, line)
	}
}

func (site *shiftSite) references(t *testing.T, line uint32) {
	t.Helper()
	result, err := site.s.handleReferences(context.Background(), mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: site.at,
		Context:                    protocol.ReferenceContext{IncludeDeclaration: true},
	}))
	if err != nil {
		t.Fatalf("handleReferences: %v", err)
	}
	if locs, ok := result.(protocol.LocationSlice); !ok || len(locs) != 2 || !site.declares(locs, line) {
		t.Errorf("references = %#v, want the use in c.go and line %d of a.go", result, line)
	}
}

func (site *shiftSite) rename(t *testing.T, line uint32) {
	t.Helper()
	result, err := site.s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{
		TextDocumentPositionParams: site.at,
		NewName:                    "Sooner",
	}))
	if err != nil {
		t.Fatalf("handleRename: %v", err)
	}
	edit, ok := result.(*protocol.WorkspaceEdit)
	if !ok {
		t.Fatalf("handleRename = %#v, want a WorkspaceEdit", result)
	}
	if edits := edit.Changes[uri.File(site.aFile)]; len(edits) != 1 || edits[0].Range.Start.Line != line {
		t.Errorf("rename edits of a.go = %+v, want one on line %d", edits, line)
	}
	if edits := edit.Changes[uri.File(site.cFile)]; len(edits) != 1 {
		t.Errorf("rename edits of c.go = %+v, want one", edits)
	}
}

// A body edit that moves declarations reindexes the edited package alone, and
// what an importer's importer asks about them is answered with where they are
// now, though its export data and theirs still say where they were.
func TestReindex_MovedDeclarations_ImporterNavigatesToNewLines(t *testing.T) {
	site := newShiftSite(t)
	// Asked before the edit too, so that c is checked and everything decoded.
	site.definition(t, site.laterLine(t, shiftBefore))

	a, b, c := site.records(t)
	writeTempFile(t, filepath.Dir(site.aFile), filepath.Base(site.aFile), shiftAfter)
	if err := site.s.reindex(context.Background(), site.s.workspace(), site.s.idx.Load(), shiftA); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	newA, newB, newC := site.records(t)
	if newA == a {
		t.Fatal("a was not reindexed")
	}
	if newB != b || newC != c {
		t.Error("b or c was reindexed by an edit that only moved what a declares")
	}

	want := site.laterLine(t, shiftAfter)
	site.definition(t, want)
	site.references(t, want)
	site.rename(t, want)
}
