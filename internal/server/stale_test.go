package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const (
	staleA = "example.com/stale/a"
	staleB = "example.com/stale/b"

	// G follows F, so that a longer body of F moves it.
	staleBefore = "package a\n\ntype T struct{}\n\nfunc F() T { return T{} }\n\nfunc G() {}\n"
	// Nothing that b or c see differs from staleBefore.
	staleBodyEdit = "package a\n\ntype T struct{}\n\nfunc F() T {\n\tvar t T\n\treturn t\n}\n\nfunc G() {}\n"
	staleDeclEdit = "package a\n\ntype T struct{ N int }\n\nfunc F() T { return T{} }\n\nfunc G() {}\n"

	staleUser = "package c\n\nimport (\n\t\"example.com/stale/a\"\n\t\"example.com/stale/b\"\n)\n\nfunc G() { b.Take(a.F()) }\n"
)

// newStaleServer returns a server over an indexed module in which c uses a's
// types through b too, and the directory it is in.
func newStaleServer(t *testing.T) (s *Server, root string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	for name, content := range map[string]string{
		"go.mod": "module example.com/stale\n\ngo 1.26\n",
		"a/a.go": staleBefore,
		"b/b.go": "package b\n\nimport \"example.com/stale/a\"\n\nfunc Take(a.T) {}\n",
		"c/c.go": staleUser,
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
	}
	s, _ = newRootExportTestServerAt(t, root)
	t.Cleanup(s.watch.Stop)
	return s, root
}

// staleChecker checks c, counting the directories checked from source on the
// way.
type staleChecker struct {
	s       *Server
	checked map[string]int
}

// check type-checks c with an importer that remembers nothing, which it
// returns.
func (c *staleChecker) check(t *testing.T, when string) *engineImporter {
	t.Helper()
	ws := c.s.workspace()
	rootExport := newRootExportSource(ws.graphSrc, c.s.overlay, c.s.idx.Load, RelativeIndexPaths(ws.root))
	rootExport.outOfDate = c.s.pending.observe
	ei := &engineImporter{
		unsaved:    c.s.unsaved,
		pending:    &c.s.pending,
		depCache:   ws.depCache,
		graphSrc:   ws.graphSrc,
		rootExport: rootExport,
		fallback:   ws.rootFallback,
		// checkSource asks for the Go version of each directory it checks.
		goVersion: func(dir string) string {
			c.checked[filepath.Base(dir)]++
			return "go1.26"
		},
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "c.go", staleUser, 0)
	if err != nil {
		t.Errorf("ParseFile: %v", err)
		return ei
	}
	var errs []string
	conf := types.Config{
		Importer: ei.importer(context.Background()),
		Error:    func(err error) { errs = append(errs, err.Error()) },
	}
	_, _ = conf.Check("example.com/stale/c", fset, []*ast.File{file}, nil)
	if len(errs) != 0 {
		t.Errorf("%s: type errors:\n%s", when, strings.Join(errs, "\n"))
	}
	return ei
}

// Between a change to a package's file and its reindex, the index serves the
// package as recorded while what it declares is the same. Once that differs, it
// and the packages importing it are checked from source together.
func TestEngineImporter_ChangedPackage_KeepsOneIdentity(t *testing.T) {
	events := []struct {
		name string
		tell func(t *testing.T, s *Server, path string)
	}{
		{"saved in the editor", func(t *testing.T, s *Server, path string) {
			t.Helper()
			err := s.handleDidSave(context.Background(), mustMarshal(t, &protocol.DidSaveTextDocumentParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			}))
			if err != nil {
				t.Errorf("handleDidSave: %v", err)
			}
		}},
		{"changed by another program", func(_ *testing.T, s *Server, path string) {
			s.watchedFilesChanged([]protocol.FileEvent{{URI: uri.File(path), Type: protocol.FileChangeTypeChanged}})
		}},
		{"found by comparing the index with the files", func(_ *testing.T, s *Server, _ string) {
			s.staleIndexPackages(context.Background())
		}},
	}
	edits := []struct {
		name, content string
		fromSource    bool
	}{
		{"inside a function body", staleBodyEdit, false},
		{"of a declaration", staleDeclEdit, true},
	}
	for _, event := range events {
		for _, edit := range edits {
			t.Run(event.name+", "+edit.name, func(t *testing.T) {
				s, root := newStaleServer(t)
				c := &staleChecker{s: s, checked: make(map[string]int)}

				c.check(t, "with the index current")
				if len(c.checked) != 0 {
					t.Errorf("checked from source with the index current: %v", c.checked)
				}

				path := filepath.Join(root, "a", "a.go")
				writeTempFile(t, filepath.Dir(path), "a.go", edit.content)
				func() {
					// Holds back the reindex the event starts.
					s.idxMu.Lock()
					defer s.idxMu.Unlock()
					event.tell(t, s, path)
					if got := s.pending.current().has(staleA); got != edit.fromSource {
						t.Errorf("a pending = %v, want %v", got, edit.fromSource)
					}
					ei := c.check(t, "before the reindex")
					assertServed(t, ei, c.checked, edit.fromSource)
				}()

				s.revalidateIndex(context.Background(), root)
				clear(c.checked)
				c.check(t, "after the reindex")
				if len(c.checked) != 0 {
					t.Errorf("checked from source after the reindex: %v", c.checked)
				}
			})
		}
	}
}

// assertServed asserts that the check ei made took a and b from source once
// each, or, if not fromSource, decoded both from the index and checked nothing.
func assertServed(t *testing.T, ei *engineImporter, checked map[string]int, fromSource bool) {
	t.Helper()
	if fromSource {
		if checked["a"] != 1 || checked["b"] != 1 {
			t.Errorf("checked from source: %v, want a and b once", checked)
		}
		return
	}
	if len(checked) != 0 {
		t.Errorf("checked from source: %v, want nothing", checked)
	}
	for _, pkgPath := range []string{staleA, staleB} {
		if _, ok := ei.decoded[pkgPath]; !ok {
			t.Errorf("%s was not decoded from the index", pkgPath)
		}
	}
}
