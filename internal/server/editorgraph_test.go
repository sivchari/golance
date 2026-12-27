package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
)

// openContent opens path through the didOpen handler with content, which its
// file need not hold.
func openContent(t *testing.T, s *Server, path, content string) {
	t.Helper()
	if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Version: 1, Text: content},
	})); err != nil {
		t.Fatalf("handleDidOpen(%s): %v", path, err)
	}
}

// countListings counts how often s asks the go command about new directories.
func countListings(s *Server) *atomic.Int32 {
	var asked atomic.Int32
	list := s.editor.list
	s.editor.list = func(ctx context.Context, opts graph.Options, dirs []string, unsaved map[string][]byte) (map[string]*graph.Package, error) {
		asked.Add(1)
		return list(ctx, opts, dirs, unsaved)
	}
	return &asked
}

// importResolves asserts that path, holding text, has no errors and that the
// definition of ident is in file.
func importResolves(t *testing.T, s *Server, path, text, ident, file string) {
	t.Helper()
	if got := messages(t, s, path); len(got) != 0 {
		t.Errorf("importer reports %q, want none", got)
	}
	if got := definitionAt(t, s, path, text, strings.Index(text, ident)); !strings.Contains(got, file) {
		t.Errorf("definition of %s = %s, want %s", ident, got, file)
	}
}

const (
	newContent = "package newpkg\n\n// Hello greets.\nfunc Hello() {}\n"
	newUses    = "package dep\n\nimport \"example.com/savemod/newpkg\"\n\n// F calls Hello.\nfunc F() { newpkg.Hello() }\n"
)

// newPackageCase is one way a package of a new directory comes to be.
type newPackageCase struct {
	name string
	// importedFirst has the importer refer to the package before it exists.
	importedFirst bool
	// opened has the editor create the file, another tool otherwise.
	opened, saved bool
}

func (c newPackageCase) run(t *testing.T) {
	const grown = newContent + "\n// Bye parts.\nfunc Bye() {}\n"
	s, paths := newIndexedServer(t)
	asked := countListings(s)
	dep := paths["dep/d.go"]
	added := filepath.Join(filepath.Dir(filepath.Dir(dep)), "newpkg", "n.go")
	openFile(t, s, dep)
	synctest.Wait()
	create := func() {
		if c.opened {
			openContent(t, s, added, newContent)
			synctest.Wait()
			if got := asked.Load(); got != 1 {
				t.Errorf("before any time passed the go command was asked %d times, want once", got)
			}
		} else {
			writeNewFile(t, added, newContent)
			s.watchedFilesChanged([]protocol.FileEvent{{URI: uri.File(added), Type: protocol.FileChangeTypeCreated}})
		}
		pauseEditing()
	}
	use := func() {
		editDoc(t, s, dep, 2, newUses)
		pauseEditing()
	}
	steps := []func(){create, use}
	if c.importedFirst {
		slices.Reverse(steps)
	}
	for _, step := range steps {
		step()
	}
	importResolves(t, s, dep, newUses, "Hello()", "n.go")
	importResolves(t, s, dep, newUses, "savemod/newpkg", "n.go")
	if c.opened {
		editDoc(t, s, added, 2, grown)
		pauseEditing()
	}
	if c.opened && c.saved {
		writeNewFile(t, added, grown)
		saveFile(t, s, added, grown)
		pauseEditing()
		importResolves(t, s, dep, newUses, "Hello()", "n.go")
	}
	if got := asked.Load(); got != 1 {
		t.Errorf("the go command was asked %d times, want once", got)
	}
	if !c.opened {
		return
	}

	closeFile(t, s, added)
	pauseEditing()
	// Only the saved package is still there.
	if got := messages(t, s, dep); (len(got) == 0) != c.saved {
		t.Errorf("importer reports %q after the file was closed", got)
	}
}

// TestEditorGraph_NewPackage asserts that the package of a directory the
// loaded graph has none for resolves for its importer, saved or not, and that
// the go command is asked about it once.
func TestEditorGraph_NewPackage(t *testing.T) {
	tests := []newPackageCase{
		{name: "not saved", opened: true},
		{name: "imported before it exists", importedFirst: true, opened: true},
		{name: "saved", opened: true, saved: true},
		{name: "created by another tool", saved: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, tt.run)
		})
	}
}

// TestEditorGraph_QueriesWaitForANewPackage asserts that a query of the index
// waits for it to have read a package the editor graph has just found.
func TestEditorGraph_QueriesWaitForANewPackage(t *testing.T) {
	s, paths := newIndexedServer(t)
	added := filepath.Join(filepath.Dir(filepath.Dir(paths["dep/d.go"])), "newpkg", "n.go")
	writeNewFile(t, added, newContent)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	s.idxMu.Lock() // no reindex begins
	unlock := sync.OnceFunc(s.idxMu.Unlock)
	defer unlock()
	openContent(t, s, added, newContent)
	waitFor(t, "queries to wait for the new package", func() bool {
		_, _, err := s.view(canceled, needCurrent)
		return err != nil
	})
	unlock()

	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if _, _, err := s.view(ctx, needCurrent); err != nil {
		t.Fatalf("the new package was not read: %v", err)
	}
}

// writeNewFile writes text to path, whose directory need not exist.
func writeNewFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestEditorGraph_UnsavedImport asserts that a change reaches the packages that
// import the changed one only through an import nobody has saved.
func TestEditorGraph_UnsavedImport(t *testing.T) {
	const unsaved = "package a\n\nimport (\n\t\"time\"\n\n\t\"example.com/savemod/b\"\n\t\"example.com/savemod/s\"\n)\n\n// V comes from b.\nvar V = b.Wait()\n\n// Use takes both.\nfunc Use(s.U, time.Duration) {}\n"
	const importer = "package e\n\nimport (\n\t\"time\"\n\n\t\"example.com/savemod/a\"\n)\n\n// F reads V.\nvar F time.Duration = a.V\n"
	tests := []struct {
		name    string
		changed string
		// direct and indirect are what a and its importer report.
		direct, indirect string
	}{
		{"declaration removed", "package b\n\n// Stop does nothing.\nfunc Stop() {}\n", "undefined: b.Wait", ""},
		{"type changed", "package b\n\n// Wait returns a word.\nfunc Wait() string { return \"\" }\n", "", "cannot use a.V"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, paths := newIndexedServer(t)
				a, b, e := paths["a/a.go"], paths["b/b.go"], paths["e/e.go"]
				openFile(t, s, a)
				openContent(t, s, e, importer)
				editDoc(t, s, a, 2, unsaved)
				pauseEditing()
				if got := messages(t, s, e); len(got) != 0 {
					t.Fatalf("importer reports %q before the change", got)
				}

				openFile(t, s, b)
				editDoc(t, s, b, 2, tt.changed)
				pauseEditing()
				for path, want := range map[string]string{a: tt.direct, e: tt.indirect} {
					got := strings.Join(messages(t, s, path), "; ")
					if want != "" && !strings.Contains(got, want) {
						t.Errorf("%s reports %q, want %q", filepath.Base(path), got, want)
					}
				}
			})
		})
	}
}

// TestEditorGraph_RemovedAfterReload asserts that a package the editor graph
// found, then loaded with the workspace, is gone once its files are.
func TestEditorGraph_RemovedAfterReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServer(t)
		dep := paths["dep/d.go"]
		root := filepath.Dir(filepath.Dir(dep))
		added := filepath.Join(root, "newpkg", "n.go")
		openFile(t, s, dep)
		editDoc(t, s, dep, 2, newUses)
		writeNewFile(t, added, newContent)
		s.watchedFilesChanged([]protocol.FileEvent{{URI: uri.File(added), Type: protocol.FileChangeTypeCreated}})
		pauseEditing()
		reload := func() {
			s.revalidateGraph(graph.Options{Dir: root}, []string{allPackagesPattern})
			pauseEditing()
		}
		reload()
		if got := messages(t, s, dep); len(got) != 0 {
			t.Fatalf("importer reports %q, want none", got)
		}

		if err := os.RemoveAll(filepath.Dir(added)); err != nil {
			t.Fatal(err)
		}
		reload()
		if got := messages(t, s, dep); len(got) == 0 {
			t.Error("importer reports nothing though the package is gone")
		}
	})
}
