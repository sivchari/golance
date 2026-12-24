package golance_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// writeFiles writes files (slash-separated relative path to content) under
// root.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

// initializeWithConfiguration performs the handshake of a client that
// supports workspace/configuration.
func (c *lspClient) initializeWithConfiguration(t *testing.T, root string) {
	t.Helper()
	params := json.RawMessage(`{"capabilities":{"workspace":{"configuration":true}},"workspaceFolders":[{"uri":` +
		string(mustJSON(t, string(uri.File(root)))) + `,"name":"ws"}]}`)
	resp := c.call(t, protocol.MethodInitialize, protocol.LSPAny(params), e2eIndexBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("initialize failed: %s", resp.Error)
	}
	c.notify(t, protocol.MethodInitialized, &protocol.InitializedParams{})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %v: %v", v, err)
	}
	return b
}

// symbolFiles returns the base names of the files workspace/symbol reports for
// a symbol named exactly name, or ok=false while the index is unavailable.
func (c *lspClient) symbolFiles(t *testing.T, name string) (files []string, ok bool) {
	t.Helper()
	resp := c.call(t, protocol.MethodWorkspaceSymbol, &protocol.WorkspaceSymbolParams{Query: name}, e2eRequestBudget)
	if len(resp.Error) > 0 {
		return nil, false
	}
	var symbols []struct {
		Name     string `json:"name"`
		Location struct {
			URI string `json:"uri"`
		} `json:"location"`
	}
	if err := json.Unmarshal(resp.Result, &symbols); err != nil {
		t.Fatalf("unmarshal workspace/symbol result: %v", err)
	}
	for _, s := range symbols {
		if strings.HasSuffix(s.Name, name) {
			files = append(files, filepath.Base(s.Location.URI))
		}
	}
	return files, true
}

// waitForSymbol polls workspace/symbol until name's presence matches want.
func waitForSymbol(t *testing.T, c *lspClient, name string, want bool) {
	t.Helper()
	deadline := time.Now().Add(e2eIndexBudget)
	for {
		files, ok := c.symbolFiles(t, name)
		if ok && (len(files) > 0) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("workspace/symbol %q: present=%v after %s, want %v", name, len(files) > 0, e2eIndexBudget, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// referenceFiles returns the base names of the files referencing the symbol at
// pos, polling until want is among them.
func referenceFiles(t *testing.T, c *lspClient, path string, pos protocol.Position, want string) {
	t.Helper()
	deadline := time.Now().Add(e2eIndexBudget)
	for {
		resp := c.call(t, protocol.MethodTextDocumentReferences, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
				Position:     pos,
			},
		}, e2eRequestBudget)
		var files []string
		if len(resp.Error) == 0 {
			var locs []protocol.Location
			if err := protocol.Unmarshal(resp.Result, &locs); err != nil {
				t.Fatalf("unmarshal references: %v", err)
			}
			for _, l := range locs {
				files = append(files, filepath.Base(l.URI.FsPath()))
			}
		}
		if slices.Contains(files, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("references = %v (error %s) after %s, want %s among them", files, resp.Error, e2eIndexBudget, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var e2eTaggedModule = map[string]string{
	"go.mod":            "module example.com/tagged\n\ngo 1.26\n",
	"lib/lib.go":        "package lib\n\n// Always exists.\nfunc Always() {}\n",
	"lib/tagged.go":     "//go:build e2e\n\npackage lib\n\n// E2EOnly needs the e2e tag.\nfunc E2EOnly() int { return 1 }\n",
	"app/app.go":        "package app\n",
	"app/app_tagged.go": "//go:build e2e\n\npackage app\n\nimport \"example.com/tagged/lib\"\n\n// Use calls E2EOnly.\nfunc Use() int { return lib.E2EOnly() }\n",
}

// TestE2E_GoplsSettings drives the binary the way an editor configured for
// gopls does: nested settings answered through workspace/configuration, then
// changed at runtime.
func TestE2E_GoplsSettings(t *testing.T) {
	skipUnlessE2E(t)

	root := t.TempDir()
	writeFiles(t, root, e2eTaggedModule)
	c := startClient(t, root)
	c.setConfiguration(`{"buildFlags":["-tags=e2e"],"hints":{"assignVariableTypes":true}}`)
	c.initializeWithConfiguration(t, root)

	declared := filepath.Join(root, "lib", "tagged.go")
	pos := protocol.Position{Line: 5, Character: 5} // "E2EOnly" in "func E2EOnly()"
	c.openFile(t, declared)
	referenceFiles(t, c, declared, pos, "app_tagged.go")

	// The client drops the tag: golance must stop serving the tagged files.
	c.setConfiguration(`{}`)
	c.notify(t, protocol.MethodWorkspaceDidChangeConfiguration, protocol.LSPAny(`{"settings":null}`))
	waitForSymbol(t, c, "E2EOnly", false)
	waitForSymbol(t, c, "Always", true)

	// And adds it back, this time pushed in the nested form Neovim sends.
	c.setConfiguration(`{"buildFlags":["-tags=e2e"]}`)
	c.notify(t, protocol.MethodWorkspaceDidChangeConfiguration, protocol.LSPAny(`{"settings":{"gopls":{"buildFlags":["-tags=e2e"]}}}`))
	waitForSymbol(t, c, "E2EOnly", true)
	referenceFiles(t, c, declared, pos, "app_tagged.go")
}

// TestE2E_GoWorkRoot opens the directory holding a go.work file that is not
// itself a module, gopls's usual multi-module layout.
func TestE2E_GoWorkRoot(t *testing.T) {
	skipUnlessE2E(t)

	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.work":  "go 1.26\n\nuse (\n\t./a\n\t./b\n)\n",
		"a/go.mod": "module example.com/a\n\ngo 1.26\n",
		"a/a.go":   "package a\n\n// Shared is used across modules.\nfunc Shared() {}\n",
		"b/go.mod": "module example.com/b\n\ngo 1.26\n",
		"b/b.go":   "package b\n\nimport \"example.com/a\"\n\n// Call uses a.\nfunc Call() { a.Shared() }\n",
	})
	c := startClient(t, root)
	c.initialize(t, root)

	declared := filepath.Join(root, "a", "a.go")
	c.openFile(t, declared)
	referenceFiles(t, c, declared, protocol.Position{Line: 3, Character: 5}, "b.go")
}
