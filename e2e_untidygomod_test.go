package golance_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// writeE2EUntidyModule writes the issue #163 repro: a module whose go.mod
// requires golang.org/x/tools but omits that module's own requirements, so
// `go list` fails with "updates to go.mod needed" until `go mod tidy`. x/tools
// (rather than the issue's testify) because the repo already depends on it, so
// it is in the module cache and the test needs no network.
func writeE2EUntidyModule(t *testing.T) e2eUntidyModule {
	t.Helper()
	repoMod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read repo go.mod: %v", err)
	}
	repoSum, err := os.ReadFile("go.sum")
	if err != nil {
		t.Fatalf("read repo go.sum: %v", err)
	}
	tools := regexp.MustCompile(`(?m)^\s*golang\.org/x/tools (v\S+)`).FindSubmatch(repoMod)
	goDirective := regexp.MustCompile(`(?m)^go (\S+)`).FindSubmatch(repoMod)
	if tools == nil || goDirective == nil {
		t.Fatal("repo go.mod lacks a golang.org/x/tools requirement or go directive")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	files := map[string]string{
		"go.mod": "module example.com/untidy\n\ngo " + string(goDirective[1]) + "\n\nrequire golang.org/x/tools " + string(tools[1]) + "\n",
		"go.sum": string(repoSum),
	}
	for name, content := range files {
		writeE2EFile(t, root, name, content)
	}

	const greetSrc = `package greet

// Hello returns a greeting.
func Hello(name string) string {
	return "hello, " + name
}
`
	const mainSrc = `package main

import (
	"fmt"

	"golang.org/x/tools/go/packages"

	"example.com/untidy/greet"
)

func main() {
	fmt.Println(greet.Hello("world"), packages.NeedName)
}
`
	return e2eUntidyModule{
		root:     root,
		files:    files,
		declFile: writeE2EFile(t, root, "greet/greet.go", greetSrc),
		callFile: writeE2EFile(t, root, "main.go", mainSrc),
		declPos:  mustPos(t, greetSrc, "func Hello", "Hello"),
		callPos:  mustPos(t, mainSrc, "greet.Hello", "Hello"),
	}
}

// e2eUntidyModule describes writeE2EUntidyModule's output: the module root,
// the go.mod/go.sum bytes written (to prove they stay untouched), and where
// greet.Hello is declared and called.
type e2eUntidyModule struct {
	root             string
	files            map[string]string
	declFile         string
	callFile         string
	declPos, callPos protocol.Position
}

// TestE2E_UntidyGoMod pins issue #163 end to end: with an untidy go.mod,
// definition and references still answer with real locations (not an error,
// not a timeout), and the user's go.mod and go.sum are left alone.
func TestE2E_UntidyGoMod(t *testing.T) {
	skipUnlessE2E(t)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	if err := exec.Command("go", "list", "golang.org/x/tools/go/packages").Run(); err != nil {
		t.Skipf("golang.org/x/tools is not in the module cache for an offline run: %v", err)
	}

	m := writeE2EUntidyModule(t)
	root, files, declFile, callFile, declPos, callPos := m.root, m.files, m.declFile, m.callFile, m.declPos, m.callPos
	c := startClient(t, root)
	c.initialize(t, root)
	c.openFile(t, callFile)
	c.waitForIndexReady(t)

	t.Run("definition", func(t *testing.T) {
		got := c.waitForNonEmptyLocations(t, protocol.MethodTextDocumentDefinition, &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(callFile)},
				Position:     callPos,
			},
		}, e2eRequestBudget)
		if len(got) != 1 || got[0].URI.FsPath() != declFile || got[0].Range.Start.Line != declPos.Line {
			t.Fatalf("definition = %+v, want %s:%d", got, declFile, declPos.Line)
		}
	})

	t.Run("references", func(t *testing.T) {
		got := c.waitForNonEmptyLocations(t, protocol.MethodTextDocumentReferences, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(declFile)},
				Position:     declPos,
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: false},
		}, e2eRequestBudget)
		found := false
		for _, l := range got {
			found = found || (l.URI.FsPath() == callFile && l.Range.Start.Line == callPos.Line)
		}
		if !found {
			t.Fatalf("references = %+v, want a location at %s:%d", got, callFile, callPos.Line)
		}
	})

	t.Run("user_module_files_untouched", func(t *testing.T) {
		for name, want := range files {
			got, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			if string(got) != want {
				t.Errorf("%s was modified by golance:\n%s", name, got)
			}
		}
	})
}
