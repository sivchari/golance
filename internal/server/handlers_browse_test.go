package server

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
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
