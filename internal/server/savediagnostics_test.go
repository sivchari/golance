package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// saveModule is a module of five packages in which dep passes a value from
// one import, b, to a function of another, a, both typed by time.Duration.
// a also refers to s, the package the tests edit; b does not, and dep never
// imports time itself. e imports only a.
var saveModule = map[string]string{
	goModName:  "module example.com/savemod\n\ngo 1.26\n",
	"s/s.go":   "package s\n\n// U is edited by the tests.\ntype U struct{ X int }\n\n// Zero returns the zero U.\nfunc Zero() U { return U{} }\n",
	"a/a.go":   "package a\n\nimport (\n\t\"time\"\n\n\t\"example.com/savemod/s\"\n)\n\n// Use takes both.\nfunc Use(s.U, time.Duration) {}\n",
	"b/b.go":   "package b\n\nimport \"time\"\n\n// Wait returns a duration.\nfunc Wait() time.Duration { return 0 }\n",
	"dep/d.go": "package dep\n\nimport (\n\t\"example.com/savemod/a\"\n\t\"example.com/savemod/b\"\n\t\"example.com/savemod/s\"\n)\n\n// F uses all three.\nfunc F() { a.Use(s.U{}, b.Wait()) }\n",
	"e/e.go":   "package e\n\nimport \"example.com/savemod/a\"\n\n// F passes a literal that only matches the unedited U.\nfunc F() { a.Use(struct{ X int }{}, 0) }\n",
}

// newIndexedServer returns a Server over saveModule with its facts index
// built and installed, and the path of each of saveModule's files.
func newIndexedServer(t *testing.T) (s *Server, paths map[string]string) {
	t.Helper()
	return newIndexedServerOver(t, saveModule)
}

// newIndexedServerOver is newIndexedServer over module.
func newIndexedServerOver(t *testing.T, module map[string]string) (s *Server, paths map[string]string) {
	t.Helper()
	return newIndexedServerWith(t, module, graph.Options{})
}

// newIndexedServerWith is newIndexedServerOver with the graph loaded under
// opts, whose Dir it sets.
func newIndexedServerWith(t *testing.T, module map[string]string, opts graph.Options) (s *Server, paths map[string]string) {
	t.Helper()
	dir := t.TempDir()
	paths = make(map[string]string, len(module))
	for rel, content := range module {
		paths[rel] = writeModuleFile(t, dir, rel, content)
	}
	opts.Dir = dir
	snap, err := graph.Load(opts, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	relative := RelativeIndexPaths(dir)
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: relative})); err != nil {
		t.Fatalf("index.Build: %v", err)
	}

	s = New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.depExportCAS = cas // isolated from the machine-global cache
	s.setWorkspace(dir, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	s.idx.Store(&indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)})
	return s, paths
}

// openFile opens path through the didOpen handler, which also checks it.
func openFile(t *testing.T, s *Server, path string) {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Version: 1, Text: string(text)},
	})); err != nil {
		t.Fatalf("handleDidOpen(%s): %v", path, err)
	}
}

// messages returns the diagnostics currently reported for path.
func messages(t *testing.T, s *Server, path string) []string {
	t.Helper()
	cp, err := s.workspace().engine.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get(%s): %v", path, err)
	}
	var out []string
	for _, d := range check.Diagnostics(cp, s.overlay) {
		out = append(out, d.Message)
	}
	return out
}

// TestHandleDidSave_DependentKeepsOneIdentityPerDependency asserts that
// saving a package whose exported type changed leaves an open dependent
// without errors: dependencies that survive the save and ones decoded again
// after it must still agree on the types they share.
func TestHandleDidSave_DependentKeepsOneIdentityPerDependency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServer(t)
		dep, low := paths["dep/d.go"], paths["s/s.go"]
		openFile(t, s, dep)
		openFile(t, s, low)
		synctest.Wait()
		if got := messages(t, s, dep); len(got) != 0 {
			t.Fatalf("dependent before the save reports %q, want none", got)
		}

		const edited = "package s\n\n// U is edited by the tests.\ntype U struct{ X, Y int }\n"
		if err := os.WriteFile(low, []byte(edited), 0o600); err != nil {
			t.Fatalf("write %s: %v", low, err)
		}
		changeDoc(t, s, low, 2, edited)
		if err := s.handleDidSave(context.Background(), mustMarshal(t, &protocol.DidSaveTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(low)},
		})); err != nil {
			t.Fatalf("handleDidSave: %v", err)
		}
		synctest.Wait()

		if got := messages(t, s, dep); len(got) != 0 {
			t.Errorf("dependent after the save reports %q, want none", got)
		}
		if paths, _ := s.unsaved.changed(); len(paths) != 0 {
			t.Errorf("files still differing from the index after the save = %q, want none", paths)
		}
	})
}
