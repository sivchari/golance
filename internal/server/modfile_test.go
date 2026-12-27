package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const untidyGoMod = `module example.com/app

go 1.26

replace (
	example.com/dep => ./dep
	example.com/spare => ./spare
)

require example.com/spare v0.0.0
`

// untidyModule imports a module its go.mod does not require and requires one
// it does not import, both replaced locally so that no test needs the network.
var untidyModule = map[string]string{
	"go.mod":         untidyGoMod,
	"main.go":        "package main\n\nimport \"example.com/dep\"\n\nfunc main() { dep.F() }\n",
	"dep/go.mod":     "module example.com/dep\n\ngo 1.26\n",
	"dep/dep.go":     "package dep\n\n// F does nothing.\nfunc F() {}\n",
	"spare/go.mod":   "module example.com/spare\n\ngo 1.26\n",
	"spare/spare.go": "package spare\n",
}

// documentRequest returns the params of a request about path at the first
// occurrence of at in text.
func documentRequest(path, text, at string) string {
	i := strings.Index(text, at)
	before := text[:max(i, 0)]
	position := fmt.Sprintf(`{"line":%d,"character":%d}`, strings.Count(before, "\n"), len(before)-strings.LastIndexByte(before, '\n')-1)
	return fmt.Sprintf(`{"textDocument":{"uri":%q},"position":%s,"range":{"start":%s,"end":%s},"context":{"includeDeclaration":true,"diagnostics":[]},"options":{"tabSize":4,"insertSpaces":false}}`,
		uri.File(path), position, position, position)
}

// wholeFile returns code action params covering text.
func wholeFile(path, text, diagnostics string) string {
	return fmt.Sprintf(`{"textDocument":{"uri":%q},"range":{"start":{"line":0,"character":0},"end":{"line":%d,"character":0}},"context":{"diagnostics":%s}}`,
		uri.File(path), strings.Count(text, "\n"), diagnostics)
}

func (c *sessionClient) actionTitles(params string) []string {
	c.t.Helper()
	var actions []struct{ Title string }
	raw := c.call(protocol.MethodTextDocumentCodeAction, params)
	if err := json.Unmarshal(raw, &actions); err != nil {
		c.t.Fatalf("code actions %s: %v", raw, err)
	}
	var titles []string
	for _, a := range actions {
		titles = append(titles, a.Title)
	}
	return titles
}

// startUntidy starts a session on untidyModule with main.go and go.mod open.
func startUntidy(t *testing.T) (c *sessionClient, root, main, mod string) {
	t.Helper()
	c, root = startModules(t, untidyModule, []string{"."}, []string{"."})
	main, mod = filepath.Join(root, "main.go"), filepath.Join(root, "go.mod")
	c.open(main)
	c.openAs(mod, "go.mod")
	return c, root, main, mod
}

func TestModFile_TidyDiagnosticsFixesAndCommands(t *testing.T) {
	c, _, main, mod := startUntidy(t)

	c.awaitDiagnostic(mod, "example.com/dep is not in your go.mod file")
	c.awaitDiagnostic(mod, "example.com/spare is not used in this module")
	c.awaitDiagnostic(main, "example.com/dep is not in your go.mod file")

	titles := c.actionTitles(wholeFile(mod, untidyGoMod, "[]"))
	for _, want := range []string{"Add example.com/dep to your go.mod file", "Remove dependency: example.com/spare"} {
		if !slices.Contains(titles, want) {
			t.Errorf("go.mod code actions %q lack %q", titles, want)
		}
	}
	titles = c.actionTitles(wholeFile(main, untidyModule["main.go"],
		`[{"range":{"start":{"line":2,"character":7},"end":{"line":2,"character":8}},"message":"could not import example.com/absent (x)"}]`))
	for _, want := range []string{"Add example.com/dep to your go.mod file", "go get package example.com/absent"} {
		if !slices.Contains(titles, want) {
			t.Errorf("main.go code actions %q lack %q", titles, want)
		}
	}

	c.call(protocol.MethodWorkspaceExecuteCommand, fmt.Sprintf(`{"command":"golance.tidy","arguments":[{"URIs":[%q]}]}`, uri.File(mod)))
	c.mu.Lock()
	edits := slices.Clone(c.edits)
	c.mu.Unlock()
	if len(edits) != 1 || !strings.Contains(edits[0], "example.com/dep v0.0.0-") {
		t.Errorf("edits applied by tidy = %q, want one adding example.com/dep", edits)
	}
	if saved, err := os.ReadFile(filepath.Clean(mod)); err != nil || string(saved) != untidyGoMod {
		t.Errorf("tidy of an open go.mod wrote it: %q, %v", saved, err)
	}

	// Unsaved content that no longer imports the module clears its diagnostic.
	c.change(main, 2, "package main\n\nfunc main() {}\n")
	c.awaitClean(main)
}

func TestModFile_Requests(t *testing.T) {
	c, root, main, mod := startUntidy(t)
	c.awaitDiagnostic(mod, "is not used")

	raw := c.call(protocol.MethodTextDocumentHover, documentRequest(mod, untidyGoMod, "example.com/spare v0"))
	if !strings.Contains(string(raw), `#### example.com/spare\n\n(main module does not need`) {
		t.Errorf("hover = %s", raw)
	}
	raw = c.call(protocol.MethodTextDocumentDocumentLink, documentRequest(mod, untidyGoMod, "module"))
	if want := string(uri.File(filepath.Join(root, "dep", "go.mod"))); !strings.Contains(string(raw), want) {
		t.Errorf("links = %s, want one to %s", raw, want)
	}
	raw = c.call(protocol.MethodTextDocumentCodeLens, documentRequest(mod, untidyGoMod, "module"))
	for _, want := range []string{"Run go mod tidy", "Create vendor directory", "Check for upgrades", "golance.upgrade_dependency"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("code lenses %s lack %q", raw, want)
		}
	}

	used := strings.Replace(untidyGoMod, "require example.com/spare v0.0.0", "require   example.com/dep v0.0.0", 1)
	c.change(mod, 2, used)
	raw = c.call(protocol.MethodTextDocumentFormatting, documentRequest(mod, used, "module"))
	if !strings.Contains(string(raw), `"newText":"require example.com/dep v0.0.0\n"`) {
		t.Errorf("formatting = %s", raw)
	}
	raw = c.call(protocol.MethodTextDocumentReferences, documentRequest(mod, used, "example.com/dep v0"))
	for _, want := range []string{string(uri.File(main)), string(uri.File(filepath.Join(root, "dep", "go.mod")))} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("references = %s, want one in %s", raw, want)
		}
	}

	c.change(mod, 3, used+"bogus\n")
	c.awaitDiagnostic(mod, "unknown directive: bogus")
	for _, method := range []string{protocol.MethodTextDocumentHover, protocol.MethodTextDocumentDocumentLink, protocol.MethodTextDocumentCodeLens} {
		if raw := c.call(method, documentRequest(mod, used, "example.com/dep v0")); !emptyAnswer(raw) {
			t.Errorf("%s on an unparsable go.mod = %s", method, raw)
		}
	}
	c.closeFile(mod)
	c.awaitClean(mod)
}

func TestExecuteCommand_ModuleOutsideWorkspace(t *testing.T) {
	c, root, _, _ := startUntidy(t)
	outside := writeModule(t, map[string]string{"go.mod": "module example.com/other\n\ngo 1.26\n"})
	raw := c.call(protocol.MethodWorkspaceExecuteCommand,
		fmt.Sprintf(`{"command":"golance.tidy","arguments":[{"URIs":[%q]}]}`, uri.File(filepath.Join(outside, "go.mod"))))
	// Any server answers an error to a command it does not know, so it must be
	// the refusal.
	if !strings.Contains(string(raw), "outside the workspace root") {
		t.Errorf("tidy outside the workspace %s = %s, want it refused", root, raw)
	}
}

// What does not come from the type checker shows while a cold build holds the
// type errors back, and stays once they are published.
func TestModFile_DiagnosticsDuringAColdBuild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	files := maps.Clone(untidyModule)
	files["main.go"] += "\nvar _ int = \"real\"\n"
	files["bad.tmpl"] = "{{ if }}x{{ end }}\n"
	root := writeModule(t, files)

	// The index build hangs until release exists, then fails.
	release := filepath.Join(t.TempDir(), "release")
	original := indexerCommand
	t.Cleanup(func() { indexerCommand = original })
	indexerCommand = func(ctx context.Context, _ string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", `while [ ! -f "$0" ]; do sleep 0.05; done; exit 1`, release) //nolint:gosec // a fixed script; release is a test temp path
	}

	c := newSessionClient(t)
	c.startFolders(root)
	main, tmpl := filepath.Join(root, "main.go"), filepath.Join(root, "bad.tmpl")
	const tidy = "example.com/dep is not in your go.mod file"
	c.open(main)
	c.openAs(tmpl, "gotmpl")
	c.awaitDiagnostic(main, tidy)
	c.awaitDiagnostic(tmpl, "missing value for if")
	for _, messages := range c.history(main) {
		for _, message := range messages {
			if !strings.Contains(message, tidy) {
				t.Errorf("main.go was published with %q before there was an index", message)
			}
		}
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatalf("release the indexer: %v", err)
	}
	c.awaitDiagnostic(main, `"real"`)
	if messages, _ := c.published(main); !containsMessage(messages, tidy) {
		t.Errorf("main.go lost its module diagnostic: %q", messages)
	}
	if messages, _ := c.published(tmpl); !containsMessage(messages, "missing value for if") {
		t.Errorf("the template lost its diagnostic: %q", messages)
	}
}
