package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	s.status.enter(indexBuilding)
	t.Cleanup(s.status.arrived)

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

func TestColdReferences_UnsavedBuildConstraint(t *testing.T) {
	const declaration = "package p\n\nfunc Hello() {}\n"
	const importer = "package q\n\nimport \"example.com/m/p\"\n\nfunc use() { p.Hello() }\n"
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName:     "module example.com/m\n\ngo 1.26\n",
		"p/p.go":      declaration,
		"q/q.go":      "package q\n\nimport _ \"example.com/m/p\"\n",
		"q/tagged.go": "//go:build golance_test_excluded\n\n" + importer,
	})
	s.closedRecheck.delay = time.Hour
	t.Cleanup(s.stopClosedRecheck)
	t.Cleanup(s.stopModuleDiagnostics)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := s.handleDidOpen(ctx, mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(paths["q/tagged.go"]), Version: 1, Text: importer},
	})); err != nil {
		t.Fatalf("handleDidOpen: %v", err)
	}
	path := paths["p/p.go"]
	params := mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     identPositionIn(t, path, []byte(declaration), "Hello", 1),
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: true},
	})
	references := func() protocol.LocationSlice {
		t.Helper()
		got, err := overUnsaved((*Server).handleReferences)(s, ctx, params)
		locs, ok := got.(protocol.LocationSlice)
		if err != nil || !ok {
			t.Fatalf("handleReferences = %v, %v", got, err)
		}
		return locs
	}
	during := references()

	indexWorkspace(t, s)
	after := references()
	if len(after) != 2 || after[1].URI != uri.File(paths["q/tagged.go"]) || !slices.Equal(during, after) {
		t.Errorf("references during the build = %v, with the index %v, want the declaration and its use in q/tagged.go", during, after)
	}
}

// What the build has read of a package is not read again, so once it changed on
// disk an answer would lack the uses of what is new in it.
func TestColdReferences_LeavesChangesOnDiskToTheIndex(t *testing.T) {
	const (
		before = "package p\n\nfunc Hello() {}\n"
		after  = before + "\nfunc Bar() {}\n"
	)
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName: "module example.com/m\n\ngo 1.26\n",
		"p/p.go":  before,
		"q/q.go":  "package q\n\nimport \"example.com/m/p\"\n\nfunc use() {\n\tp.Hello()\n\tp.Bar()\n}\n",
	})
	path := paths["p/p.go"]
	references := func(text, name string) ([]xref.Location, bool) {
		return s.coldReferences(t.Context(), uri.File(path), identPositionIn(t, path, []byte(text), name, 1), true)
	}
	// This reads p, as declaring the one and using it from q.
	if locs, ok := references(before, "Hello"); !ok || len(locs) != 2 {
		t.Fatalf("references to Hello before the change answered %t: %v, want two", ok, locs)
	}
	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := s.handleDidChangeWatchedFiles(t.Context(), mustMarshal(t, &protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{URI: uri.File(path), Type: protocol.FileChangeTypeChanged}},
	})); err != nil {
		t.Fatalf("handleDidChangeWatchedFiles: %v", err)
	}
	if locs, ok := references(after, "Bar"); ok {
		t.Errorf("references to Bar = %v, want them left to the index", locs)
	}
}

// After an unsaved change to what a package declares, references during the
// build are those the index gives, though the importer, which is not open, was
// checked before the change.
func TestColdReferences_AfterAnUnsavedChange_MatchesTheIndex(t *testing.T) {
	const (
		head   = "package p\n\n"
		before = head + "type T struct{}\n\nfunc Hello() {}\n"
	)
	for how, tt := range map[string]struct{ after, name string }{
		"added declaration": {before + "\nfunc Hi() {}\n", "Hi"},
		"renamed function":  {head + "type T struct{}\n\nfunc Hi() {}\n", "Hi"},
		"added parameter":   {head + "type T struct{}\n\nfunc Hello(n int) {}\n", "Hello"},
		"removed type":      {head + "func Hello() {}\n", "Hello"},
	} {
		t.Run(how, func(t *testing.T) {
			s, paths := newAnsweringServerOver(t, map[string]string{
				goModName: "module example.com/m\n\ngo 1.26\n",
				"p/p.go":  before,
				"q/q.go":  "package q\n\nimport \"example.com/m/p\"\n\nfunc use(p.T) {\n\tp.Hello()\n\tp.Hi()\n}\n",
			})
			// What the change schedules for later must not outlive the test.
			s.closedRecheck.delay = time.Hour
			t.Cleanup(s.stopClosedRecheck)
			t.Cleanup(s.stopModuleDiagnostics)
			path := paths["p/p.go"]
			// This reads p and checks q against it.
			if _, ok := s.coldReferences(t.Context(), uri.File(path), identPositionIn(t, path, []byte(before), "Hello", 1), true); !ok {
				t.Fatal("references to Hello before the change were left to the index")
			}
			if err := s.handleDidOpen(t.Context(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Version: 1, Text: tt.after},
			})); err != nil {
				t.Fatalf("handleDidOpen: %v", err)
			}
			position := identPositionIn(t, path, []byte(tt.after), tt.name, 1)
			early, ok := s.coldReferences(t.Context(), uri.File(path), position, true)
			if !ok {
				t.Fatalf("references to %s were left to the index", tt.name)
			}
			during := s.toLSPLocations(t.Context(), early)

			root, snap := s.workspace().root, s.workspace().snap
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

			// As registered: the index alone holds what is on disk.
			got, err := overUnsaved((*Server).handleReferences)(s, t.Context(), mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
					Position:     position,
				},
				Context: protocol.ReferenceContext{IncludeDeclaration: true},
			}))
			if err != nil {
				t.Fatalf("handleReferences(%s): %v", tt.name, err)
			}
			if after, ok := got.(protocol.LocationSlice); !ok || len(after) != 2 || !slices.Equal(during, after) {
				t.Errorf("references to %s during the build = %v, with the index %v, want the declaration and its use in q", tt.name, during, got)
			}
		})
	}
}

// What the packages naming a declaration cannot tell is left to the index.
func TestColdReferences_LeavesOtherSymbolsToTheIndex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newAnsweringServerNoIndex(t)
	s.status.enter(indexBuilding)
	t.Cleanup(s.status.arrived)

	file := filepath.Join(s.workspace().root, "greet", "greet.go")
	text, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	openDoc(t, s, file, string(text))

	references := func(name string) ([]xref.Location, bool) {
		return s.coldReferences(context.Background(), uri.File(file), identPositionIn(t, file, text, name, 1), true)
	}
	for _, name := range []string{"string"} {
		if locs, ok := references(name); ok {
			t.Errorf("coldReferences(%s) = %v, want it left to the index", name, locs)
		}
	}
	// An index that is only slow to open, as one another session holds is,
	// leaves everything to it.
	s.status.enter(indexRebuilding)
	if locs, ok := references("Greeting"); ok {
		t.Errorf("coldReferences(Greeting) with no build = %v, want it left to the index", locs)
	}
}
