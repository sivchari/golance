package golance_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const browseSource = `// Package p does things.
package p

import "strings"

// T holds a name.
type T struct{ Name string }

// Upper returns the name in upper case.
func (t *T) Upper() string {
	return strings.ToUpper(t.Name)
}

var Built = func() string { return strings.Repeat("x", 3) }()
`

// initializeShowing initializes a client that opens the documents the server
// names.
func (c *lspClient) initializeShowing(t *testing.T, root string) {
	t.Helper()
	resp := c.call(t, protocol.MethodInitialize, &protocol.InitializeParams{
		Capabilities: protocol.ClientCapabilities{Window: &protocol.WindowClientCapabilities{
			ShowDocument: &protocol.ShowDocumentClientCapabilities{Support: true},
		}},
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: uri.File(root), Name: filepath.Base(root)}}),
		},
	}, e2eIndexBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("initialize failed: %s", resp.Error)
	}
	c.notify(t, protocol.MethodInitialized, &protocol.InitializedParams{})
}

// browseAction returns the source.doc or source.assembly action titled title
// at the first occurrence of at, waiting for the first index to resolve the
// imports.
func (c *lspClient) browseAction(t *testing.T, path, at, title string) *protocol.CodeAction {
	t.Helper()
	before, _, ok := strings.Cut(browseSource, at)
	if !ok {
		t.Fatalf("%q is not in the source", at)
	}
	before += at
	pos := protocol.Position{
		Line:      uint32(strings.Count(before, "\n")),                       //nolint:gosec // a short fixture
		Character: uint32(len(before) - strings.LastIndex(before, "\n") - 1), //nolint:gosec // a short fixture
	}
	var found *protocol.CodeAction
	var titles []string
	if !eventually(e2eIndexBudget, func() bool {
		resp := c.call(t, protocol.MethodTextDocumentCodeAction, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Range:        protocol.Range{Start: pos, End: pos},
			Context:      protocol.CodeActionContext{Only: []protocol.CodeActionKind{"source.doc", "source.assembly"}},
		}, e2eIndexBudget)
		if len(resp.Error) > 0 {
			t.Fatalf("codeAction: %s", resp.Error)
		}
		var actions []protocol.CodeAction
		if err := protocol.Unmarshal(resp.Result, &actions); err != nil {
			t.Fatalf("unmarshal the actions: %v", err)
		}
		titles = titles[:0]
		for i := range actions {
			if actions[i].Title == title {
				found = &actions[i]
				return true
			}
			titles = append(titles, actions[i].Title)
		}
		return false
	}) {
		t.Fatalf("no action %q in %q", title, titles)
	}
	return found
}

// show runs a and returns the document the server asks to have shown.
func (c *lspClient) show(t *testing.T, a *protocol.CodeAction) (path, content string, line int) {
	t.Helper()
	resp := c.call(t, protocol.MethodWorkspaceExecuteCommand, &protocol.ExecuteCommandParams{
		Command: a.Command.Command, Arguments: a.Command.Arguments,
	}, e2eIndexBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("%s: %s", a.Title, resp.Error)
	}
	return c.shownDocument(t)
}

func (c *lspClient) shownDocument(t *testing.T) (path, content string, line int) {
	t.Helper()
	timeout := time.After(e2eRequestBudget)
	for {
		select {
		case r := <-c.requests:
			if r.method != protocol.MethodWindowShowDocument {
				continue
			}
			var p protocol.ShowDocumentParams
			if err := json.Unmarshal(r.params, &p); err != nil {
				t.Fatalf("showDocument params: %v", err)
			}
			path = p.URI.FsPath()
			data, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatalf("read the shown document: %v", err)
			}
			if p.Selection != nil {
				line = int(p.Selection.Start.Line)
			}
			return path, string(data), line
		case <-timeout:
			t.Fatal("no window/showDocument request")
		}
	}
}

// goArch is the architecture the server's builds are for.
func goArch() string {
	if arch := os.Getenv("GOARCH"); arch != "" {
		return arch
	}
	return runtime.GOARCH
}

// checkUnsavedListing edits the file without saving it and expects the edit
// in the listing.
func (c *lspClient) checkUnsavedListing(t *testing.T, path string) {
	t.Helper()
	c.changeFile(t, path, 2, strings.Replace(browseSource, "Upper() string", "Shout() string", 1))
	_, content, _ := c.show(t, c.browseAction(t, path, "return strings.ToUp", "Browse "+goArch()+" assembly for Shout"))
	if !strings.Contains(content, "(*T).Shout STEXT") {
		t.Errorf("the listing of the unsaved method:\n%s", content)
	}
	resp := c.call(t, protocol.MethodWorkspaceExecuteCommand, &protocol.ExecuteCommandParams{
		Command: "golance.browse_assembly", Arguments: []protocol.LSPAny{protocol.LSPAny("{}")},
	}, e2eIndexBudget)
	if len(resp.Error) == 0 {
		t.Error("a command naming no file succeeded")
	}
}

// TestE2EBrowseDocumentationAndAssembly runs the two actions that show a
// document, and checks that the documents are gone after shutdown.
func TestE2EBrowseDocumentationAndAssembly(t *testing.T) {
	skipUnlessE2E(t)
	root := t.TempDir()
	path := filepath.Join(root, "p", "p.go")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for name, content := range map[string]string{filepath.Join(root, "go.mod"): "module example.com/browse\n\ngo 1.24\n", path: browseSource} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	c := startClient(t, root)
	c.initializeShowing(t, root)
	c.openFile(t, path)

	doc, content, line := c.show(t, c.browseAction(t, path, "func (t *T) Up", "Browse documentation for method (*T).Upper"))
	if got := strings.Split(content, "\n")[line]; got != "### func (*T) Upper" {
		t.Errorf("the cursor is on %q in:\n%s", got, content)
	}
	for _, want := range []string{"# package p", "Package p does things.", "Upper returns the name in upper case."} {
		if !strings.Contains(content, want) {
			t.Errorf("the documentation lacks %q:\n%s", want, content)
		}
	}
	_, content, _ = c.show(t, c.browseAction(t, path, "strings.ToUp", "Browse documentation for func strings.ToUpper"))
	if !strings.Contains(content, "func ToUpper(s string) string") {
		t.Errorf("the documentation of strings lacks ToUpper:\n%.2000s", content)
	}

	listing, content, _ := c.show(t, c.browseAction(t, path, "return strings.ToUp", "Browse "+goArch()+" assembly for Upper"))
	if !strings.Contains(content, "example.com/browse/p.(*T).Upper STEXT") || strings.Contains(content, "p.init STEXT") {
		t.Errorf("the listing of Upper:\n%s", content)
	}
	_, content, _ = c.show(t, c.browseAction(t, path, "var Built = func", "Browse "+goArch()+" assembly for package initializer"))
	if !strings.Contains(content, "p.init STEXT") || strings.Contains(content, "Upper STEXT") {
		t.Errorf("the listing of the initializer:\n%s", content)
	}

	c.checkUnsavedListing(t, path)

	c.stop(t)
	for _, name := range []string{doc, listing, filepath.Dir(doc)} {
		if _, err := os.Stat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is left after shutdown: %v", name, err)
		}
	}
}
