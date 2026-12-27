package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

const workFile = "go 1.26\n\nuse (\n\t./a\n\t./nomod\n)\n"

var workWorkspace = map[string]string{
	"go.mod":                 "module example.com/t\n\ngo 1.26\n",
	"main.go":                "package main\n\nfunc main() {}\n",
	"work/go.work":           workFile,
	"work/a/go.mod":          "module example.com/a\n\ngo 1.26\n",
	"work/nomod/placeholder": "",
}

func TestWorkFile_Features(t *testing.T) {
	c, root := startModules(t, workWorkspace, []string{"."}, []string{"."})
	work := filepath.Join(root, "work", "go.work")
	c.openAs(work, "go.work")
	c.awaitDiagnostic(work, "directory ./nomod does not contain a module")

	raw := c.call(protocol.MethodTextDocumentHover, documentRequest(work, workFile, "./a"))
	if !strings.Contains(string(raw), `"value":"example.com/a"`) {
		t.Errorf("hover = %s", raw)
	}
	var list struct{ Items []struct{ Label string } }
	raw = c.call(protocol.MethodTextDocumentCompletion, documentRequest(work, workFile, "a\n"))
	if err := json.Unmarshal(raw, &list); err != nil || len(list.Items) != 1 || list.Items[0].Label != "a" {
		t.Errorf("completion = %s, want the directory a", raw)
	}

	untidy := "go 1.26\nuse   ./a\n"
	c.change(work, 2, untidy)
	c.awaitClean(work)
	raw = c.call(protocol.MethodTextDocumentFormatting, documentRequest(work, untidy, "go"))
	if !strings.Contains(string(raw), `"newText":"\nuse ./a\n"`) {
		t.Errorf("formatting = %s", raw)
	}
	c.change(work, 3, "go 1.26\nuse (\n")
	c.awaitDiagnostic(work, "syntax error")
}
