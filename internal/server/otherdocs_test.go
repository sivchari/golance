package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// syncBuffer is a bytes.Buffer safe for a logger shared with server
// goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var documentFiles = map[string]string{
	"go.mod":             "module example.com/docs\n\ngo 1.26\n",
	"go.sum":             "example.com/x v1.0.0 h1:aaaa=\n",
	"main.go":            "package main\n\nfunc main() {}\n",
	"page.tmpl":          "{{.Title}}\n",
	"nested/go.mod":      "module example.com/docs/nested\n\ngo 1.26\n",
	"nested/nested.go":   "package nested\n",
	"ws/go.work":         "go 1.26\n\nuse ./mod\n",
	"ws/mod/go.mod":      "module example.com/ws\n\ngo 1.26\n",
	"ws/mod/ws.go":       "package ws\n",
	"nested/page.gotmpl": "{{.Name}}\n",
}

// startDocuments starts a session on documentFiles' root, logging into logs.
func startDocuments(t *testing.T) (c *sessionClient, root string, logs *syncBuffer) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root = writeModule(t, documentFiles)
	prebuildIndex(t, root)
	c = newSessionClient(t)
	logs = &syncBuffer{}
	c.s.logger = log.New(logs, "", 0)
	c.startFolders(root)
	return c, root, logs
}

func (c *sessionClient) openAs(path, languageID string) {
	c.t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		c.t.Fatalf("read %s: %v", path, err)
	}
	c.notify(protocol.MethodTextDocumentDidOpen, fmt.Sprintf(
		`{"textDocument":{"uri":%q,"languageId":%q,"version":1,"text":%s}}`, uri.File(path), languageID, jsonString(c.t, string(text))))
}

// emptyAnswer reports whether raw is a response carrying no result.
func emptyAnswer(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "null", "[]", `{"data":[]}`, `{"isIncomplete":false,"items":[]}`:
		return true
	}
	return false
}

// goOnlyMethods are requests gopls answers for Go source only.
var goOnlyMethods = []string{
	protocol.MethodTextDocumentSignatureHelp,
	protocol.MethodTextDocumentImplementation,
	protocol.MethodTextDocumentTypeDefinition,
	protocol.MethodTextDocumentDeclaration,
	protocol.MethodTextDocumentPrepareRename,
	protocol.MethodTextDocumentRename,
	protocol.MethodTextDocumentFoldingRange,
	protocol.MethodTextDocumentSelectionRange,
	protocol.MethodTextDocumentPrepareCallHierarchy,
	protocol.MethodTextDocumentPrepareTypeHierarchy,
}

// otherMethods are the remaining per-document requests.
var otherMethods = []string{
	protocol.MethodTextDocumentHover,
	protocol.MethodTextDocumentDefinition,
	protocol.MethodTextDocumentReferences,
	protocol.MethodTextDocumentDocumentSymbol,
	protocol.MethodTextDocumentDocumentHighlight,
	protocol.MethodTextDocumentDocumentLink,
	protocol.MethodTextDocumentCompletion,
	protocol.MethodTextDocumentCodeLens,
	protocol.MethodTextDocumentCodeAction,
	protocol.MethodTextDocumentFormatting,
	protocol.MethodTextDocumentRangeFormatting,
	protocol.MethodTextDocumentInlayHint,
	protocol.MethodTextDocumentSemanticTokensFull,
	protocol.MethodTextDocumentSemanticTokensRange,
}

func (c *sessionClient) checkEmptyAnswers(path string, methods []string) {
	c.t.Helper()
	zero := `{"line":0,"character":0}`
	for _, method := range methods {
		raw := c.call(method, fmt.Sprintf(
			`{"textDocument":{"uri":%q},"position":%s,"positions":[%s],"range":{"start":%s,"end":%s},"context":{"includeDeclaration":true,"diagnostics":[]},"options":{"tabSize":4,"insertSpaces":false},"newName":"x"}`,
			uri.File(path), zero, zero, zero, zero))
		if !emptyAnswer(raw) {
			c.t.Errorf("%s on %s = %s, want no result", method, filepath.Base(path), raw)
		}
	}
}

// checkSilent reports a diagnostic published or a line logged for any of
// paths.
func (c *sessionClient) checkSilent(logs *syncBuffer, paths ...string) {
	c.t.Helper()
	for _, path := range paths {
		if messages, _ := c.published(path); len(messages) != 0 {
			c.t.Errorf("diagnostics for %s = %q, want none", filepath.Base(path), messages)
		}
		for line := range strings.Lines(logs.String()) {
			if strings.Contains(line, path) {
				c.t.Errorf("logged about %s: %s", filepath.Base(path), line)
			}
		}
	}
}

func TestDocuments_NotGoSource_Silent(t *testing.T) {
	c, root, logs := startDocuments(t)
	main := filepath.Join(root, "main.go")
	c.open(main)
	c.awaitClean(main)

	docs := []struct{ file, languageID string }{
		{"go.mod", "go.mod"},
		{"go.sum", "go.sum"},
		{"page.tmpl", "gotmpl"},
		{"ws/go.work", "go.work"},
	}
	var paths []string
	for _, d := range docs {
		path := filepath.Join(root, filepath.FromSlash(d.file))
		paths = append(paths, path)
		c.openAs(path, d.languageID)
		c.checkEmptyAnswers(path, goOnlyMethods)
		c.notify(protocol.MethodTextDocumentDidChange, fmt.Sprintf(
			`{"textDocument":{"uri":%q,"version":2},"contentChanges":[{"text":%s}]}`, uri.File(path), jsonString(t, documentFiles[d.file])))
		c.save(path, documentFiles[d.file])
	}
	sum := filepath.Join(root, "go.sum")
	c.checkEmptyAnswers(sum, otherMethods)
	for _, path := range paths {
		c.closeFile(path)
	}
	// A later request is answered only once the notifications before it ran.
	c.checkEmptyAnswers(main, []string{protocol.MethodTextDocumentFoldingRange})
	c.checkSilent(logs, paths...)
}

func TestDocuments_NotGoSource_LoadsItsModule(t *testing.T) {
	tests := []struct {
		name, file, languageID, module string
	}{
		{"go.mod", "nested/go.mod", "go.mod", "nested"},
		{"template", "nested/page.gotmpl", "tmpl", "nested"},
		{"go.work below the root", "ws/go.work", "go.work", "ws"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, root, logs := startDocuments(t)
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			c.openAs(path, tt.languageID)
			module := filepath.Join(root, tt.module)
			awaitLoaded(t, "the session of "+tt.module, func() bool {
				for _, s := range c.s.sessions() {
					if s.key.root == module && s.workspace() != nil {
						return true
					}
				}
				return false
			})
			c.checkSilent(logs, path)
		})
	}
}
