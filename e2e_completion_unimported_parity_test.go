package golance_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// unimportedSite is a statement completed at its end, and the item both
// servers are expected to offer there.
type unimportedSite struct {
	typed, label, importPath string
}

type editedItem struct {
	Label    string `json:"label"`
	TextEdit struct {
		NewText string `json:"newText"`
	} `json:"textEdit"`
	AdditionalTextEdits []struct {
		NewText string `json:"newText"`
	} `json:"additionalTextEdits"`
}

// TestE2E_GoplsParity_CompletionUnimported completes standard library
// packages and members in a module importing none of them, and compares
// with gopls what accepting each inserts.
func TestE2E_GoplsParity_CompletionUnimported(t *testing.T) {
	skipUnlessE2E(t)
	if goplsPath() == "" {
		t.Skip("gopls not found on PATH; skipping gopls-parity check")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	const head = "package bare\n\nfunc takes(n int) {}\n\nfunc use() {\n\t"
	const tail = "\n}\n"
	path := filepath.Join(root, "bare.go")
	for name, content := range map[string]string{"go.mod": "module example.com/bare\n\ngo 1.26\n", "bare.go": head + tail} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	gl := startClient(t, root)
	initializeWithSnippets(t, gl, root)
	gl.waitForIndexReady(t)
	gp := startGoplsClient(t, root)
	initializeWithSnippets(t, gp, root)
	clients := []*lspClient{gl, gp}
	for _, c := range clients {
		drainNotifications(t, c)
		c.openFile(t, path)
	}

	sites := []unimportedSite{
		{"take", "takes", ""},
		{"strc", "strconv", "strconv"},
		{"slices.So", "Sort", "slices"},
		{"slices.", "Sort", "slices"},
		{"strings.Build", "Builder", "strings"},
		{"math.MaxInt6", "MaxInt64", "math"},
		{"rand.IntN", "IntN", "math/rand/v2"},
		{"rand.Prim", "Prime", "crypto/rand"},
	}
	for i, site := range sites {
		var texts [2]string
		var found [2]bool
		for j, c := range clients {
			c.changeFile(t, path, int32(i+2), head+site.typed+tail) //nolint:gosec // a handful of sites
			pos := protocol.Position{Line: 5, Character: uint32(1 + len(site.typed))}
			texts[j], found[j] = acceptedText(t, c, path, pos, site)
		}
		t.Logf("%-14s golance %v %q  gopls %v %q", site.typed, found[0], texts[0], found[1], texts[1])
		if found[1] && (!found[0] || texts[0] != texts[1]) {
			t.Errorf("%s: golance offers %q: %v inserting %q, gopls inserts %q", site.typed, site.label, found[0], texts[0], texts[1])
		}
		if !found[0] {
			t.Errorf("%s: golance does not offer %q importing %q", site.typed, site.label, site.importPath)
		}
	}
}

// initializeWithSnippets is lspClient.initialize for a client that takes
// snippets, with every setting left at its default.
func initializeWithSnippets(t *testing.T, c *lspClient, root string) {
	t.Helper()
	yes := true
	params := &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: uri.File(root), Name: filepath.Base(root)}}),
		},
		Capabilities: protocol.ClientCapabilities{Window: showsProgress(), TextDocument: &protocol.TextDocumentClientCapabilities{
			Completion: &protocol.CompletionClientCapabilities{CompletionItem: &protocol.ClientCompletionItemOptions{SnippetSupport: &yes}},
		}},
	}
	if resp := c.call(t, protocol.MethodInitialize, params, e2eIndexBudget); len(resp.Error) > 0 {
		t.Fatalf("initialize failed: %s", resp.Error)
	}
	c.notify(t, protocol.MethodInitialized, &protocol.InitializedParams{})
}

// acceptedText returns what c's item for site replaces the typed text with,
// asking until there is one: gopls loads the workspace after "initialize"
// returns.
func acceptedText(t *testing.T, c *lspClient, path string, pos protocol.Position, site unimportedSite) (string, bool) {
	t.Helper()
	deadline := time.Now().Add(e2eRequestBudget / 4)
	for {
		for _, item := range completionEdits(t, c, path, pos) {
			if item.Label == site.label && importsPath(item, site.importPath) {
				return item.TextEdit.NewText, true
			}
		}
		if time.Now().After(deadline) {
			return "", false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// importsPath reports whether accepting item imports path, or nothing if
// path is empty.
func importsPath(item editedItem, path string) bool {
	if path == "" {
		return len(item.AdditionalTextEdits) == 0
	}
	for _, edit := range item.AdditionalTextEdits {
		if strings.Contains(edit.NewText, `"`+path+`"`) {
			return true
		}
	}
	return false
}

func completionEdits(t *testing.T, c *lspClient, path string, pos protocol.Position) []editedItem {
	t.Helper()
	resp := c.call(t, protocol.MethodTextDocumentCompletion, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     pos,
		},
	}, e2eRequestBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("completion failed: %s", resp.Error)
	}
	var items []editedItem
	if err := json.Unmarshal(resp.Result, &items); err == nil {
		return items
	}
	var list struct {
		Items []editedItem `json:"items"`
	}
	if err := json.Unmarshal(resp.Result, &list); err != nil {
		t.Fatalf("unmarshal completion result: %v (raw=%s)", err, resp.Result)
	}
	return list.Items
}
