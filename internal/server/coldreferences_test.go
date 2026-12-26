package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// References to a package-level declaration are answered while the index is
// still being built, with what the index answers once it is there.
func TestHandleReferences_DuringIndexBuild_MatchesTheIndex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newAnsweringServerNoIndex(t)
	root, snap := s.workspace().root, s.workspace().snap
	s.indexBuild.begin()
	t.Cleanup(s.indexBuild.release)

	file := filepath.Join(root, "greet", "greet.go")
	text, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	openDoc(t, s, file, string(text))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	references := func(name string, includeDecl bool) protocol.LocationSlice {
		t.Helper()
		got, err := s.handleReferences(ctx, mustMarshal(t, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     identPositionIn(t, file, text, name, 1),
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: includeDecl},
		}))
		if err != nil {
			t.Fatalf("handleReferences(%s): %v", name, err)
		}
		locs, ok := got.(protocol.LocationSlice)
		if !ok {
			t.Fatalf("handleReferences(%s) = %T, want protocol.LocationSlice", name, got)
		}
		return locs
	}
	queries := []struct {
		name        string
		includeDecl bool
	}{{"Greeting", true}, {"Greeting", false}, {"Hello", true}, {"Hello", false}}
	during := make([]protocol.LocationSlice, len(queries))
	for i, q := range queries {
		during[i] = references(q.name, q.includeDecl)
	}

	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)
	if s.openIndexAfterBuild(context.Background(), dbPath, nil, "", 0) {
		t.Fatal("openIndexAfterBuild locked = true, want false")
	}
	t.Cleanup(func() { _ = s.idx.Load().db.Close() })

	for i, q := range queries {
		after := references(q.name, q.includeDecl)
		if len(after) == 0 {
			t.Fatalf("references(%s, %t) with the index is empty", q.name, q.includeDecl)
		}
		if len(during[i]) != len(after) {
			t.Errorf("references(%s, %t) during the build = %v, with the index %v", q.name, q.includeDecl, during[i], after)
			continue
		}
		for j := range after {
			if during[i][j] != after[j] {
				t.Errorf("references(%s, %t)[%d] during the build = %v, with the index %v", q.name, q.includeDecl, j, during[i][j], after[j])
			}
		}
	}
}

// What the packages naming a declaration cannot tell is left to the index.
func TestColdReferences_LeavesOtherSymbolsToTheIndex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newAnsweringServerNoIndex(t)
	s.indexBuild.begin()
	t.Cleanup(s.indexBuild.release)

	file := filepath.Join(s.workspace().root, "greet", "greet.go")
	text, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	openDoc(t, s, file, string(text))

	references := func(name string) ([]xref.Location, bool) {
		return s.coldReferences(context.Background(), uri.File(file), identPositionIn(t, file, text, name, 1), true)
	}
	for _, name := range []string{"Text", "name", "string"} {
		if locs, ok := references(name); ok {
			t.Errorf("coldReferences(%s) = %v, want it left to the index", name, locs)
		}
	}
	// An index that is only slow to open, as one another session holds is,
	// leaves everything to it.
	s.buildingCold.Store(false)
	if locs, ok := references("Greeting"); ok {
		t.Errorf("coldReferences(Greeting) with no build = %v, want it left to the index", locs)
	}
}
