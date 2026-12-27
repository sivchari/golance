package golance_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// awaitDiagnostics consumes publishDiagnostics notifications until path's
// latest one satisfies ok.
func (c *lspClient) awaitDiagnostics(t *testing.T, path, what string, ok func(messages []string) bool) {
	t.Helper()
	want := string(uri.File(path))
	deadline := time.After(e2eIndexBudget)
	var last []string
	for {
		select {
		case n := <-c.diagnostics:
			if n.uri != want {
				continue
			}
			last = make([]string, len(n.diags))
			for i := range n.diags {
				last[i] = fmt.Sprint(n.diags[i].Message)
			}
			if ok(last) {
				return
			}
		case <-deadline:
			t.Fatalf("%s: no diagnostics %s within %s; last %q", path, what, e2eIndexBudget, last)
		}
	}
}

func noMessages(messages []string) bool { return len(messages) == 0 }

func someMessage(substr string) func([]string) bool {
	return func(messages []string) bool {
		return slices.ContainsFunc(messages, func(m string) bool { return strings.Contains(m, substr) })
	}
}

const e2eRootLib = "package lib\n\n// Greet greets.\nfunc Greet(name string) string { return name }\n"

// TestE2E_NestedModuleReplacingParent opens a module whose nested module
// replaces it with "../", the layout of cluster-api's test directory.
func TestE2E_NestedModuleReplacingParent(t *testing.T) {
	skipUnlessE2E(t)

	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":      "module example.com/root\n\ngo 1.26\n",
		"lib/lib.go":  e2eRootLib,
		"test/go.mod": "module example.com/root/test\n\ngo 1.26\n\nrequire example.com/root v0.0.0\n\nreplace example.com/root => ../\n",
		"test/use.go": "package test\n\nimport \"example.com/root/lib\"\n\n// Use calls Greet.\nfunc Use() string { return lib.Greet(\"y\") }\n",
	})
	c := startClient(t, root)
	c.initialize(t, root)

	declared := filepath.Join(root, "lib", "lib.go")
	use := filepath.Join(root, "test", "use.go")
	c.openFile(t, declared)
	c.openFile(t, use)
	c.awaitDiagnostics(t, use, "empty", noMessages)
	referenceFiles(t, c, declared, protocol.Position{Line: 3, Character: 5}, "use.go")

	c.changeFile(t, declared, 2, strings.Replace(e2eRootLib, "(name string) string { return name }", `(name int) string { return "" }`, 1))
	c.awaitDiagnostics(t, use, "about the unsaved signature", someMessage("as int value"))

	c.saveFile(t, declared, e2eRootLib)
	c.changeFile(t, declared, 3, e2eRootLib)
	c.awaitDiagnostics(t, use, "empty after the revert", noMessages)
}

// TestE2E_UnrelatedFolders opens two folders holding unrelated modules.
func TestE2E_UnrelatedFolders(t *testing.T) {
	skipUnlessE2E(t)

	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"a/go.mod": "module example.com/a\n\ngo 1.26\n",
		"a/a.go":   "package a\n\n// Alpha is used.\nfunc Alpha() {}\n",
		"a/use.go": "package a\n\n// UseAlpha uses it.\nfunc UseAlpha() { Alpha() }\n",
		"b/go.mod": "module example.com/b\n\ngo 1.26\n",
		"b/b.go":   "package b\n\n// Beta is used.\nfunc Beta() {}\n",
		"b/use.go": "package b\n\n// UseBeta uses it.\nfunc UseBeta() { Beta() }\n",
	})
	c := startClient(t, root)
	folders := []protocol.WorkspaceFolder{
		{URI: uri.File(filepath.Join(root, "a")), Name: "a"},
		{URI: uri.File(filepath.Join(root, "b")), Name: "b"},
	}
	resp := c.call(t, protocol.MethodInitialize, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable(folders),
		},
	}, e2eIndexBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("initialize failed: %s", resp.Error)
	}
	c.notify(t, protocol.MethodInitialized, &protocol.InitializedParams{})

	for dir, pos := range map[string]protocol.Position{
		"a": {Line: 3, Character: 5},
		"b": {Line: 3, Character: 5},
	} {
		declared := filepath.Join(root, dir, dir+".go")
		c.openFile(t, declared)
		c.awaitDiagnostics(t, declared, "empty", noMessages)
		referenceFiles(t, c, declared, pos, "use.go")
	}
	waitForSymbol(t, c, "UseAlpha", true)
	waitForSymbol(t, c, "UseBeta", true)
}
