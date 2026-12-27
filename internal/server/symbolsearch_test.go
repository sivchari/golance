package server

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// A session that searches and ends at once leaves the symbols of the
// dependencies behind, so that the next one does not parse them.
func TestSymbolCache_KeptByASessionThatEndsAtOnce(t *testing.T) {
	modCache := t.TempDir()
	dir := filepath.Join(modCache, "example.com", "dep@v1.0.0")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	file := writeTempFile(t, dir, "dep.go", "package dep\n\nfunc BeforeTheRestart() {}\n")
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	snap := &graph.Snapshot{Packages: map[string]*graph.Package{
		"example.com/dep": {ImportPath: "example.com/dep", Name: "dep", Dir: dir, GoFiles: []string{file}},
	}}
	session := func() []string {
		s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
		s.depExportCAS = cas
		s.config.load.Store(&graph.Options{Env: map[string]string{envGOMODCACHE: modCache}})
		s.ws.Store(&workspace{snap: snap})
		found, err := s.symbolIndex().Search(t.Context(), "TheRestart", 10)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		s.ws.Store(nil)
		s.Stop()
		var names []string
		for _, symbol := range found {
			names = append(names, symbol.Name)
		}
		return names
	}

	first := session()
	writeTempFile(t, dir, "dep.go", "package dep\n\nfunc AfterTheRestart() {}\n")
	second := session()

	if want := []string{"BeforeTheRestart"}; !slices.Equal(first, want) || !slices.Equal(second, want) {
		t.Errorf("the sessions found %v then %v, want %v from both", first, second, want)
	}
}

// A document change is handled while the list of files to search is being
// replaced, which waits on nothing the change needs.
func TestSymbolsChanged_DoesNotWaitForAListing(t *testing.T) {
	s, _, _ := newTestServer(t)
	s.symbolIndex()

	s.symbols.mu.Lock()
	defer s.symbols.mu.Unlock()
	reported := make(chan struct{})
	go func() {
		s.symbolsChanged("/w/p.go")
		close(reported)
	}()
	select {
	case <-reported:
	case <-time.After(10 * time.Second):
		t.Error("the report waited for the listing")
	}
}

// The symbols of a Go release and of a module are kept, each under one key,
// but not those of a development tree, of files outside them and the module
// cache, or of a file being edited.
func TestSymbolKeys(t *testing.T) {
	s, _, _ := newTestServer(t)
	goroot := t.TempDir()
	version := filepath.Join(goroot, "VERSION")
	if err := os.WriteFile(version, []byte("go1.99.0\ntime 2030-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pkg := func(dir string) *graph.Package {
		return &graph.Package{Dir: dir, GoFiles: []string{filepath.Join(dir, "a.go")}}
	}
	std := pkg(filepath.Join(goroot, "src", "runtime"))
	snap := &graph.Snapshot{Packages: map[string]*graph.Package{"runtime": std}}

	release := s.symbolKeys(snap)(std)
	if release == 0 || s.symbolKeys(snap)(pkg(filepath.Join(goroot, "src", "os"))) != release {
		t.Error("the packages of a release have no common key")
	}
	if err := os.WriteFile(version, []byte("go1.99.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.symbolKeys(snap)(std) == release {
		t.Error("another release has the same key")
	}

	modCache := t.TempDir()
	s.config.load.Store(&graph.Options{Env: map[string]string{envGOMODCACHE: modCache}})
	module := func(elem ...string) uint64 {
		return s.symbolKeys(snap)(pkg(filepath.Join(modCache, filepath.Join(elem...))))
	}
	one := module("example.com", "m@v1.0.0")
	if one == 0 || module("example.com", "m@v1.0.0", "sub") != one {
		t.Error("the packages of a module have no common key")
	}
	if module("example.com", "m@v1.1.0") == one {
		t.Error("another version of a module has the same key")
	}

	if key := s.symbolKeys(snap)(pkg(t.TempDir())); key != 0 {
		t.Errorf("a package elsewhere has key %d", key)
	}
	s.overlay.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(std.GoFiles[0])},
	})
	if key := s.symbolKeys(snap)(std); key != 0 {
		t.Errorf("a package with an open file has key %d", key)
	}
	s.overlay.DidClose(&protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(std.GoFiles[0])},
	})
	if err := os.Rename(version, version+".cache"); err != nil {
		t.Fatal(err)
	}
	if key := s.symbolKeys(snap)(std); key != 0 {
		t.Errorf("a package of a development tree has key %d", key)
	}
}
