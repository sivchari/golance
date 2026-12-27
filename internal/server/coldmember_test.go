package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

// newAnsweringServerOver is newAnsweringServerNoIndex over module, with the
// index build held under way for the length of the test.
func newAnsweringServerOver(t *testing.T, module map[string]string) (s *Server, paths map[string]string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	paths = make(map[string]string, len(module))
	for name, content := range module {
		paths[name] = writeModuleFile(t, dir, name, content)
	}
	snap, err := graph.Load(graph.Options{Dir: filepath.Dir(paths[goModName])}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s = New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.buildingCold.Store(true)
	s.setWorkspace(dir, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	awaitServerPersisting(t, s)
	s.indexBuild.begin()
	t.Cleanup(s.indexBuild.release)
	return s, paths
}

// While the index is being built, a field and a method reached through types
// defined from another package's lead to their declarations, though the file
// does not import that package.
func TestDefinition_DuringIndexBuild_MemberOfUnimportedPackage(t *testing.T) {
	files, marks := renameMarks(unimportedFieldModule)
	s, paths := newAnsweringServerOver(t, files)
	m := &markedModule{s: s, paths: paths, files: files, marks: marks}
	openDoc(t, s, paths["main.go"], files["main.go"])

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, tt := range []struct{ use, decl string }{
		{"config", "decl"},
		{"gauge", "decl"},
		{"get", "idecl"},
		{"read", "idecl"},
	} {
		result, err := s.handleDefinition(ctx, mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: m.at(tt.use)}))
		if err != nil {
			t.Fatalf("handleDefinition(%s): %v", tt.use, err)
		}
		locations, ok := result.(protocol.LocationSlice)
		if !ok || len(locations) != 1 {
			t.Errorf("definition at %q = %v, want one location", tt.use, result)
			continue
		}
		got, want := m.where(t, locations[0].URI, locations[0].Range), m.marked(tt.decl)[0]
		if got != want {
			t.Errorf("definition at %q = %s, want %s", tt.use, got, want)
		}
	}
	if s.idx.Load() != nil {
		t.Fatal("an index was opened; the test is about the time without one")
	}
}
