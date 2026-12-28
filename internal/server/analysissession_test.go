package server

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// analyzedNestedModules has a finding with a fix in a nested module.
var analyzedNestedModules = map[string]string{
	"go.mod":      "module example.com/root\n\ngo 1.26\n",
	"r/r.go":      "package r\n",
	"test/go.mod": "module example.com/root/test\n\ngo 1.26\n",
	"test/x/x.go": "package x\n\n// T drops the first element.\nfunc T(s []int) []int { return s[1:len(s)] }\n",
}

// The session of a module opened alongside another must run analyzers, offer
// their fixes and follow the server's "analyses" setting.
func TestSession_NestedModule_RunsAnalyzers(t *testing.T) {
	c, root := startModules(t, analyzedNestedModules, []string{".", "test"}, []string{"."})
	x := filepath.Join(root, "test", "x", "x.go")
	c.open(x)
	// simplifyslice's finding, beside which a staticcheck check reports the
	// same expression.
	simplifiable := func(message string) bool { return strings.HasPrefix(message, "unneeded:") }
	var finding string
	awaitLoaded(t, "the simplifyslice finding in x", func() bool {
		messages, _ := c.published(x)
		i := slices.IndexFunc(messages, simplifiable)
		if i < 0 {
			return false
		}
		finding = messages[i]
		return true
	})

	params := fmt.Sprintf(`{"textDocument":{"uri":%q},"range":{"start":{"line":3,"character":0},"end":{"line":3,"character":0}},`+
		`"context":{"only":["quickfix"],"diagnostics":[{"source":"compiler","message":%s,`+
		`"range":{"start":{"line":3,"character":0},"end":{"line":3,"character":0}}}]}}`, uri.File(x), jsonString(t, finding))
	var actions []protocol.CodeAction
	raw := c.call(protocol.MethodTextDocumentCodeAction, params)
	if err := protocol.Unmarshal(raw, &actions); err != nil || len(actions) != 1 {
		t.Fatalf("codeAction = %s (%v), want the fix of %q", raw, err, finding)
	}

	c.s.SetAnalyses(map[string]bool{"simplifyslice": false})
	awaitLoaded(t, "the finding to be withdrawn", func() bool {
		messages, _ := c.published(x)
		return !slices.ContainsFunc(messages, simplifiable)
	})
}

// A code action to resolve names its file only in its data.
func TestDocumentPath_CodeActionData(t *testing.T) {
	want := filepath.Join(t.TempDir(), "x.go")
	params, err := json.Marshal(map[string]any{"title": "Inline", "data": codeActionData{URI: uri.File(want)}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := documentPath(params); got != want {
		t.Errorf("documentPath(%s) = %q, want %q", params, got, want)
	}
}

// What the client says at initialize, and its settings then and later, hold
// in a module opened alongside another.
func TestSession_NestedModule_FollowsClientSettings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, map[string]string{
		"go.mod":      "module example.com/root\n\ngo 1.26\n",
		"r/r.go":      "package r\n",
		"test/go.mod": "module example.com/root/test\n\ngo 1.26\n",
		"test/x/x.go": "package x\n\n// T drops the first element.\nfunc T(s []int) []int { return s[1:len(s)] }\n",
		"test/y/y.go": "package y\n\n// Take returns n.\nfunc Take(n int) int { return n }\n\nfunc use() {\n\tTak\n}\n",
	})
	prebuildIndex(t, root)
	prebuildIndex(t, filepath.Join(root, "test"))
	c := newSessionClient(t)
	c.call(protocol.MethodInitialize, fmt.Sprintf(`{"capabilities":{"textDocument":{"completion":{"completionItem":{"snippetSupport":true}}}},`+
		`"initializationOptions":{"usePlaceholders":true,"hoverKind":"NoDocumentation"},"workspaceFolders":%s}`, folderList(t, []string{root})))
	c.notify(protocol.MethodInitialized, `{}`)

	x, y := filepath.Join(root, "test", "x", "x.go"), filepath.Join(root, "test", "y", "y.go")
	c.open(x)
	c.open(y)
	c.awaitDiagnostic(x, "unneeded:")
	c.awaitDiagnostic(y, "undefined: Tak")
	if child := c.s.set.sessionFor(y); child == c.s || child.connection != c.s.connection {
		t.Fatal("nested module must have its own session on the same connection")
	}

	completion := c.call(protocol.MethodTextDocumentCompletion,
		fmt.Sprintf(`{"textDocument":{"uri":%q},"position":{"line":6,"character":4}}`, uri.File(y)))
	if want := "Take(${1:n int})"; !strings.Contains(string(completion), want) {
		t.Errorf("completion = %s, want the placeholders %q", completion, want)
	}

	hover := func() string {
		return string(c.call(protocol.MethodTextDocumentHover,
			fmt.Sprintf(`{"textDocument":{"uri":%q},"position":{"line":3,"character":5}}`, uri.File(y))))
	}
	const doc = "Take returns n."
	if got := hover(); !strings.Contains(got, "func Take") || strings.Contains(got, doc) {
		t.Errorf("hover = %s, want the declaration without %q", got, doc)
	}

	c.notify(protocol.MethodWorkspaceDidChangeConfiguration,
		`{"settings":{"gopls":{"hoverKind":"FullDocumentation","staticcheck":false,"analyses":{"simplifyslice":false}}}}`)
	awaitLoaded(t, "the documentation in the hover", func() bool { return strings.Contains(hover(), doc) })
	c.awaitClean(x)
}
