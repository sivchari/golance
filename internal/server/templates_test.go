package server

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const (
	pageTemplate = "{{range .Items}}\n  {{template \"row\" .}}\n{{end}}\n"
	rowTemplate  = "{{define \"row\"}}<td>{{.Name}}</td>{{end}}\n"
)

var templateWorkspace = map[string]string{
	"go.mod":          "module example.com/t\n\ngo 1.26\n",
	"main.go":         "package main\n\nfunc main() {}\n",
	"web/page.html":   pageTemplate,
	"web/row.html":    rowTemplate,
	"web/open.gotmpl": pageTemplate,
}

// Templates named by templateExtensions are read from the workspace, those of
// other names count while open.
func TestTemplates_DiagnosticsAndCrossFileFeatures(t *testing.T) {
	c, root := startModules(t, templateWorkspace, []string{"."}, []string{"."})
	c.setSection(`{"templateExtensions":["html"]}`)
	c.notify(protocol.MethodWorkspaceDidChangeConfiguration, `{"settings":{"gopls":{"templateExtensions":["html"]}}}`)
	page := filepath.Join(root, "web", "page.html")
	row := filepath.Join(root, "web", "row.html")
	c.openAs(page, "html")

	at := documentRequest(page, pageTemplate, `row" .`)
	tests := []struct {
		method string
		want   []string
	}{
		{protocol.MethodTextDocumentDefinition, []string{string(uri.File(row))}},
		{protocol.MethodTextDocumentReferences, []string{string(uri.File(row)), string(uri.File(page))}},
		{protocol.MethodTextDocumentHover, []string{`template row\n(add definition)`}},
		{protocol.MethodTextDocumentDocumentHighlight, []string{`"kind":2`}},
		// This client declares no hierarchy of symbols, so it gets locations.
		{protocol.MethodTextDocumentDocumentSymbol, []string{`"name":"Items"`, `"location":`}},
		{protocol.MethodTextDocumentSemanticTokensFull, []string{`"data":[0,0,16,15,0,1,2,20,15,0,1,0,7,15,0]`}},
	}
	for _, tt := range tests {
		raw := c.call(tt.method, at)
		for _, want := range tt.want {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s = %s, want %s", tt.method, raw, want)
			}
		}
	}
	if syms := templateSymbols([]byte(pageTemplate)); !slices.ContainsFunc(syms, func(sym protocol.DocumentSymbol) bool {
		return sym.Name == "row" && sym.Detail != nil && *sym.Detail == "Package(use)"
	}) {
		t.Errorf("templateSymbols = %+v, want row with the detail Package(use)", syms)
	}

	c.change(page, 2, pageTemplate+"{{.It")
	raw := c.call(protocol.MethodTextDocumentCompletion, fmt.Sprintf(`{"textDocument":{"uri":%q},"position":{"line":3,"character":5}}`, uri.File(page)))
	if !strings.Contains(string(raw), `"label":"Items"`) {
		t.Errorf("completion = %s", raw)
	}
	c.change(page, 3, pageTemplate+"{{if}}\n")
	c.awaitDiagnostic(page, "missing value for if")
	c.change(page, 4, pageTemplate)
	c.awaitClean(page)

	// A template created later is found once the client reports it.
	added := filepath.Join(root, "web", "more.html")
	if err := os.WriteFile(added, []byte(rowTemplate), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c.notify(protocol.MethodWorkspaceDidChangeWatchedFiles, fmt.Sprintf(`{"changes":[{"uri":%q,"type":1}]}`, uri.File(added)))
	if raw := c.call(protocol.MethodTextDocumentDefinition, at); !strings.Contains(string(raw), string(uri.File(added))) {
		t.Errorf("definition after a template was added = %s, want %s too", raw, added)
	}
	c.closeFile(page)
}
