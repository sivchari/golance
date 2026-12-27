package server

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

func TestHandleCodeAction_BrowseNeedsShowDocument(t *testing.T) {
	const src = "package p\n\nfunc F() {}\n"
	for _, show := range []bool{true, false} {
		s, root := newActionServer(t, map[string]string{"p/p.go": src}, codeActionClient{showDocument: show})
		path := filepath.Join(root, "p", "p.go")
		openDoc(t, s, path, src)
		actions := codeActionsAt(t, s, path, spanOf(t, path, "F"), protocol.CodeActionContext{Only: []protocol.CodeActionKind{"source"}})
		var got []protocol.CodeActionKind
		for i := range actions {
			if k := *actions[i].Kind; k == kindSourceDoc || k == kindSourceAssembly {
				got = append(got, k)
			}
		}
		if show && len(got) != 2 || !show && len(got) != 0 {
			t.Errorf("showDocument=%v: offered %q", show, got)
		}
	}
}

// go build leaves test files out, so their code is listed from a test build.
func TestBrowseAssembly_TestFiles(t *testing.T) {
	const (
		inPackage = "package p\n\nfunc inPackage() int { return F() }\n"
		external  = "package p_test\n\nfunc external() int { return 2 }\n"
	)
	s, root := newActionServer(t, map[string]string{
		"p/p.go":      "package p\n\nfunc F() int { return 1 }\n",
		"p/p_test.go": inPackage,
		"p/x_test.go": external,
	}, codeActionClient{showDocument: true})
	t.Cleanup(func() { _ = s.browse.close() })
	for _, tc := range []struct{ file, src, name string }{
		{"p_test.go", inPackage, "inPackage"},
		{"x_test.go", external, "external"},
	} {
		path := filepath.Join(root, "p", tc.file)
		openDoc(t, s, path, tc.src)
		actions := codeActionsAt(t, s, path, spanOf(t, path, "return"), protocol.CodeActionContext{Only: []protocol.CodeActionKind{kindSourceAssembly}})
		if want := "Browse " + s.goarch() + " assembly for " + tc.name; len(actions) != 1 || actions[0].Title != want {
			t.Errorf("%s: offered %+v, want %q", tc.file, actions, want)
		}
		output, err := s.compileListing(t.Context(), path)
		if err != nil {
			t.Fatalf("%s: compileListing: %v", tc.file, err)
		}
		listing := langfeat.FilterAssembly(output, &langfeat.AssemblyTarget{File: path, From: 3, To: 3})
		if !strings.Contains(string(listing), "."+tc.name+" STEXT") {
			t.Errorf("%s: listing:\n%s", tc.file, listing)
		}
	}
}

func TestCodeActionClientFrom_ShowDocument(t *testing.T) {
	params := &protocol.InitializeParams{Capabilities: protocol.ClientCapabilities{Window: &protocol.WindowClientCapabilities{
		ShowDocument: &protocol.ShowDocumentClientCapabilities{Support: true},
	}}}
	if !codeActionClientFrom(params).showDocument {
		t.Error("the announced support is not read")
	}
	if codeActionClientFrom(&protocol.InitializeParams{}).showDocument {
		t.Error("support is assumed")
	}
}

func TestBrowseFiles(t *testing.T) {
	var b browseFiles
	first, err := b.write([]byte("one"), ".md", "doc", "example.com/m/../p")
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	again, err := b.write([]byte("two"), ".md", "doc", "example.com/m/../p")
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if first != again || filepath.Dir(first) != b.dir {
		t.Errorf("wrote %s then %s under %s", first, again, b.dir)
	}
	if err := b.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(first)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory is left: %v", err)
	}
	if _, err := b.write([]byte("three"), ".md", "doc"); !errors.Is(err, errBrowseClosed) {
		t.Errorf("write after close: %v", err)
	}
}

func TestHandleExecuteCommand_BrowseRefusesFilesOutsideTheWorkspace(t *testing.T) {
	s, _ := newActionServer(t, map[string]string{"p/p.go": "package p\n"}, codeActionClient{showDocument: true})
	args := commandArgs(browseArgs{URI: "file:///etc/hosts"})
	for _, run := range []func(context.Context, []protocol.LSPAny) error{s.execBrowseDoc, s.execBrowseAssembly} {
		if err := run(t.Context(), args); err == nil {
			t.Error("a file outside the workspace was accepted")
		}
	}
}

// The listing is of what the editor's build settings compile: its build
// flags and its env, GOARCH included.
func TestCompileListing_FollowsBuildSettings(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/listing\n\ngo 1.26\n")
	writeModuleFile(t, root, "p/doc.go", "package p\n")
	writeModuleFile(t, root, "p/tagged.go", "//go:build listed\n\npackage p\n\nfunc Tagged(n int) int { return n + 1 }\n")
	s := newTestServerAtRoot(t, root)
	t.Cleanup(func() { _ = s.browse.close() })
	snap, err := graph.Load(graph.Options{Dir: root, BuildFlags: []string{"-tags=listed"}, Env: map[string]string{"GOOS": "linux", "GOARCH": "riscv64"}}, "./...")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s.setWorkspace(root, snap)

	if got := s.goarch(); got != "riscv64" {
		t.Errorf("goarch() = %q, want riscv64", got)
	}
	listing, err := s.compileListing(t.Context(), filepath.Join(root, "p", "tagged.go"))
	if err != nil {
		t.Fatalf("compileListing: %v", err)
	}
	// Only riscv64 assembly moves a doubleword with MOV and ADDI.
	for _, want := range []string{"example.com/listing/p.Tagged STEXT", "ADDI"} {
		if !strings.Contains(string(listing), want) {
			t.Errorf("listing lacks %q:\n%s", want, listing)
		}
	}
}
