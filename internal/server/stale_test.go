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

// Between a change to a package's file and its reindex, the index still serves
// the packages importing it, which refer to its types as recorded. From the
// event that tells of the change, they are checked from source with it.
func TestEngineImporter_ChangedPackage_KeepsOneIdentity(t *testing.T) {
	// The edit is inside a function body: nothing that b or c see changes.
	const before = "package a\n\ntype T struct{}\n\nfunc F() T { return T{} }\n"
	const after = "package a\n\ntype T struct{}\n\nfunc F() T {\n\tvar t T\n\treturn t\n}\n"
	const user = "package c\n\nimport (\n\t\"example.com/stale/a\"\n\t\"example.com/stale/b\"\n)\n\nfunc G() { b.Take(a.F()) }\n"
	files := map[string]string{
		"go.mod": "module example.com/stale\n\ngo 1.26\n",
		"a/a.go": before,
		"b/b.go": "package b\n\nimport \"example.com/stale/a\"\n\nfunc Take(a.T) {}\n",
		"c/c.go": user,
	}

	tests := []struct {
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
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			for name, content := range files {
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
			}
			s, _ := newRootExportTestServerAt(t, root)
			t.Cleanup(s.watch.Stop)
			ws := s.workspace()
			checked := make(map[string]int)
			ei := &engineImporter{
				unsaved:    s.unsaved,
				pending:    &s.pending,
				depCache:   ws.depCache,
				graphSrc:   ws.graphSrc,
				rootExport: newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(root)),
				fallback:   ws.rootFallback,
				// checkSource asks for the Go version of each directory it checks.
				goVersion: func(dir string) string {
					checked[filepath.Base(dir)]++
					return "go1.26"
				},
			}
			check := func(when string) {
				t.Helper()
				fset := token.NewFileSet()
				file, err := parser.ParseFile(fset, "c.go", user, 0)
				if err != nil {
					t.Errorf("ParseFile: %v", err)
					return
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
			}

			check("with the index current")
			if len(checked) != 0 {
				t.Errorf("checked from source with the index current: %v", checked)
			}

			path := filepath.Join(root, "a", "a.go")
			writeTempFile(t, filepath.Dir(path), "a.go", after)
			func() {
				// Holds back the reindex the event starts.
				s.idxMu.Lock()
				defer s.idxMu.Unlock()
				tt.tell(t, s, path)
				check("before the reindex")
			}()
			if checked["a"] != 1 || checked["b"] != 1 {
				t.Errorf("checked from source before the reindex: %v, want a and b once", checked)
			}

			s.revalidateIndex(context.Background(), root)
			clear(checked)
			check("after the reindex")
			if len(checked) != 0 {
				t.Errorf("checked from source after the reindex: %v", checked)
			}
		})
	}
}
