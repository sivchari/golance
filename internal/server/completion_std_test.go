package server

import (
	"context"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

// newModuleServer returns a server over a new module holding files, which
// imports nothing they do not: most of the standard library is outside its
// import graph.
func newModuleServer(t *testing.T, files map[string]string) (*Server, string) {
	t.Helper()
	return newModuleServerWith(t, graph.Options{}, files)
}

// newModuleServerWith is newModuleServer with the module loaded under the
// build flags and env of opts.
func newModuleServerWith(t *testing.T, opts graph.Options, files map[string]string) (*Server, string) {
	t.Helper()
	// go list reports resolved paths, and requests must name the same ones.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	files["go.mod"] = "module example.com/bare\n\ngo 1.26\n"
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	opts.Dir = root
	snap, err := graph.Load(opts, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	s.setCompletionClient(snippetClient())
	return s, root
}

// completeExpr completes at the marker of expr, written as a statement of
// the module's bare.go.
func completeExpr(t *testing.T, s *Server, root, expr string) ([]protocol.CompletionItem, bool) {
	t.Helper()
	path := filepath.Join(root, "bare.go")
	pos := openSource(t, s, path, "package bare\n\nfunc use() {\n\t"+expr+"\n}\n")
	return completionAt(t, s, path, pos)
}

// importing returns the items labeled label that add an import of path.
func importing(items []protocol.CompletionItem, label, path string) []protocol.CompletionItem {
	return slices.DeleteFunc(slices.Clone(items), func(it protocol.CompletionItem) bool {
		return it.Label != label || len(it.AdditionalTextEdits) != 1 ||
			!strings.Contains(it.AdditionalTextEdits[0].NewText, `"`+path+`"`)
	})
}

func TestHandleCompletion_StandardLibraryOutsideTheGraph(t *testing.T) {
	s, root := newModuleServer(t, map[string]string{"bare.go": "package bare\n"})
	cases := []struct {
		name, expr, label, importPath, newText string
	}{
		{"package name", "strc<>", "strconv", "strconv", "strconv"},
		{"function", "slices.So<>", "Sort", "slices", "Sort(${1:})"},
		{"nothing typed after the dot", "slices.<>", "Sort", "slices", "Sort(${1:})"},
		{"type", "strings.Build<>", "Builder", "strings", "Builder"},
		{"constant", "math.MaxInt6<>", "MaxInt64", "math", "MaxInt64"},
		{"versioned path", "rand.IntN<>", "IntN", "math/rand/v2", "IntN(${1:})"},
		{"same name, another package", "rand.Prim<>", "Prime", "crypto/rand", "Prime(${1:})"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, _ := completeExpr(t, s, root, tc.expr)
			found := importing(items, tc.label, tc.importPath)
			if len(found) != 1 {
				t.Fatalf("got %d items %q importing %q, want 1; %d items in all", len(found), tc.label, tc.importPath, len(items))
			}
			if edit, ok := found[0].TextEdit.(*protocol.InsertReplaceEdit); !ok || edit.NewText != tc.newText {
				t.Errorf("TextEdit = %#v, want new text %q", found[0].TextEdit, tc.newText)
			}
			if strings.Contains(found[0].AdditionalTextEdits[0].NewText, `rand "`) {
				t.Errorf("import is renamed: %q", found[0].AdditionalTextEdits[0].NewText)
			}
		})
	}

	t.Run("internal packages are left out", func(t *testing.T) {
		for _, expr := range []string{"bytealg.<>", "bytea<>"} {
			items, _ := completeExpr(t, s, root, expr)
			for i := range items {
				if len(items[i].AdditionalTextEdits) > 0 {
					t.Errorf("%s: offers %q: %q", expr, items[i].Label, items[i].AdditionalTextEdits[0].NewText)
				}
			}
		}
	})

	t.Run("documentation", func(t *testing.T) {
		path := filepath.Join(root, "bare.go")
		pos := openSource(t, s, path, "package bare\n\nfunc use() {\n\tslices.BinarySearc<>\n}\n")
		items, _ := completionAt(t, s, path, pos)
		resolved, err := s.handleCompletionResolve(context.Background(), mustMarshal(t, itemLabeled(t, items, "BinarySearch")))
		if err != nil {
			t.Fatalf("handleCompletionResolve: %v", err)
		}
		got, ok := resolved.(*protocol.CompletionItem)
		if !ok {
			t.Fatalf("result = %#v", resolved)
		}
		doc, ok := got.Documentation.(protocol.String)
		if !ok || !strings.Contains(string(doc), "BinarySearch searches") {
			t.Errorf("Documentation = %#v, want the doc comment", got.Documentation)
		}
	})
}

// TestHandleCompletion_OpenedWithNothingTyped follows a client that opens
// completion on an empty line and filters what it got as the user types: it
// only asks again if told the list is incomplete.
func TestHandleCompletion_OpenedWithNothingTyped(t *testing.T) {
	s, root := newModuleServer(t, map[string]string{"bare.go": "package bare\n"})

	items, incomplete := completeExpr(t, s, root, "<>")
	if !incomplete && len(importing(items, "strconv", "strconv")) == 0 {
		t.Fatal("a complete list without strconv: typing its name would never offer it")
	}
	items, _ = completeExpr(t, s, root, "strc<>")
	if len(importing(items, "strconv", "strconv")) != 1 {
		t.Errorf("after typing strc, strconv is not offered among %d items", len(items))
	}
}

// TestHandleCompletion_PrefersPackagesTheWorkspaceUses checks the choice
// between packages of one name.
func TestHandleCompletion_PrefersPackagesTheWorkspaceUses(t *testing.T) {
	s, root := newModuleServer(t, map[string]string{
		"bare.go":    "package bare\n",
		"sub/sub.go": "package sub\n\nimport \"math/rand/v2\"\n\nvar _ = rand.IntN\n",
	})

	items, incomplete := completeExpr(t, s, root, "rand.<>")
	if len(importing(items, "IntN", "math/rand/v2")) != 1 {
		t.Fatalf("no IntN of math/rand/v2 among %d items, incomplete=%v: %v", len(items), incomplete, items)
	}
	for i := range items {
		if edits := items[i].AdditionalTextEdits; len(edits) > 0 && !strings.Contains(edits[0].NewText, `"math/rand/v2"`) {
			t.Errorf("%q imports another package: %q", items[i].Label, edits[0].NewText)
		}
	}
	// Typing a name math/rand/v2 lacks brings in the others.
	if !incomplete {
		t.Error("the list is not marked incomplete")
	}
	items, _ = completeExpr(t, s, root, "rand.Prim<>")
	if len(importing(items, "Prime", "crypto/rand")) != 1 {
		t.Errorf("Prime of crypto/rand is not offered among %d items", len(items))
	}
}

// A package written for a newer Go than this parser offers what it declares,
// what follows a body the parser cannot read included.
func TestSourcePackage_Read_BodyTheParserDoesNotKnow(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\nfunc sum(v [2]int) int { return v[0] + v[1] }\n\n" +
		"func Unparsable() int {\n\treturn sum(={1, 2})\n}\n\ntype Status string\n"
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	var pkg sourcePackage
	pkg.read(&build.Default, dir)

	var got []string
	for i := range pkg.symbols {
		got = append(got, pkg.symbols[i].Name)
	}
	if want := []string{"Unparsable", "Status"}; !slices.Equal(got, want) {
		t.Errorf("read lists %q, want %q", got, want)
	}
}

// The standard library offered is the one the editor's build settings
// compile, not the one of the platform golance runs on.
func TestHandleCompletion_StandardLibraryFollowsBuildSettings(t *testing.T) {
	cases := []struct {
		name, goos, goarch, expr, label, importPath string
		want                                        int
	}{
		{"a package of the target only", "js", "wasm", "js.Glob<>", "Global", "syscall/js", 1},
		{"a symbol of the target only", "linux", "amd64", "syscall.EpollCre<>", "EpollCreate1", "syscall", 1},
		{"a symbol of another platform", "linux", "amd64", "syscall.Kqueu<>", "Kqueue", "syscall", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"GOOS": tc.goos, "GOARCH": tc.goarch}
			s, root := newModuleServerWith(t, graph.Options{Env: env}, map[string]string{"bare.go": "package bare\n"})
			items, _ := completeExpr(t, s, root, tc.expr)
			if got := len(importing(items, tc.label, tc.importPath)); got != tc.want {
				t.Errorf("%d items %q importing %q, want %d; %d items in all", got, tc.label, tc.importPath, tc.want, len(items))
			}
		})
	}
}
