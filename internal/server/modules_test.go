package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// notified records the notifications the tests assert on.
func (c *sessionClient) notified(method string, params json.RawMessage) {
	if method == protocol.MethodProgress || method == protocol.MethodWindowShowMessage || method == protocol.MethodWindowLogMessage {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.tellLocked(method, params)
		return
	}
	if method != protocol.MethodTextDocumentPublishDiagnostics {
		return
	}
	var p struct {
		URI         string `json:"uri"`
		Diagnostics []struct {
			Message string `json:"message"`
		} `json:"diagnostics"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	messages := make([]string, len(p.Diagnostics))
	for i, d := range p.Diagnostics {
		messages[i] = d.Message
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.diagnostics == nil {
		c.diagnostics = make(map[string][]string)
	}
	c.diagnostics[p.URI] = messages
	if c.publishedLog == nil {
		c.publishedLog = make(map[string][][]string)
	}
	c.publishedLog[p.URI] = append(c.publishedLog[p.URI], messages)
}

// history returns the messages of every publication for path.
func (c *sessionClient) history(path string) [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.publishedLog[string(uri.File(path))])
}

// published returns the messages last published for path, ok=false if none
// were published at all.
func (c *sessionClient) published(path string) (messages []string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	messages, ok = c.diagnostics[string(uri.File(path))]
	return messages, ok
}

// awaitLoaded is eventually with room for a module to be loaded and indexed
// first, which under -race on a busy machine can exceed eventually's limit.
func awaitLoaded(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// awaitClean waits until path's last published diagnostics are empty.
func (c *sessionClient) awaitClean(path string) {
	c.t.Helper()
	awaitLoaded(c.t, "clean diagnostics for "+path, func() bool {
		messages, ok := c.published(path)
		return ok && len(messages) == 0
	})
}

// awaitDiagnostic waits until one of path's published diagnostics contains
// substr.
func (c *sessionClient) awaitDiagnostic(path, substr string) {
	c.t.Helper()
	awaitLoaded(c.t, fmt.Sprintf("a diagnostic containing %q for %s", substr, path), func() bool {
		messages, _ := c.published(path)
		return slices.ContainsFunc(messages, func(m string) bool { return strings.Contains(m, substr) })
	})
}

func (c *sessionClient) open(path string) {
	c.t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		c.t.Fatalf("read %s: %v", path, err)
	}
	c.notify(protocol.MethodTextDocumentDidOpen, fmt.Sprintf(
		`{"textDocument":{"uri":%q,"languageId":"go","version":1,"text":%s}}`, uri.File(path), jsonString(c.t, string(text))))
}

func (c *sessionClient) change(path string, version int, text string) {
	c.t.Helper()
	c.notify(protocol.MethodTextDocumentDidChange, fmt.Sprintf(
		`{"textDocument":{"uri":%q,"version":%d},"contentChanges":[{"text":%s}]}`, uri.File(path), version, jsonString(c.t, text)))
}

func (c *sessionClient) save(path, text string) {
	c.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		c.t.Fatalf("write %s: %v", path, err)
	}
	c.notify(protocol.MethodTextDocumentDidSave, fmt.Sprintf(
		`{"textDocument":{"uri":%q},"text":%s}`, uri.File(path), jsonString(c.t, text)))
}

func (c *sessionClient) closeFile(path string) {
	c.t.Helper()
	c.notify(protocol.MethodTextDocumentDidClose, fmt.Sprintf(`{"textDocument":{"uri":%q}}`, uri.File(path)))
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return string(b)
}

// positionParams returns the params of a position request on the first
// occurrence of symbol following context in path's saved content.
func positionParams(t *testing.T, path, context, symbol string) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for i, line := range strings.Split(string(text), "\n") {
		if at := strings.Index(line, context+symbol); at >= 0 {
			return fmt.Sprintf(`"textDocument":{"uri":%q},"position":{"line":%d,"character":%d}`, uri.File(path), i, at+len(context))
		}
	}
	t.Fatalf("%s: %q not found", path, context+symbol)
	return ""
}

// locationsOf returns the slash-separated paths, relative to root, that a
// location-list request names, sorted and without duplicates.
func (c *sessionClient) locationsOf(root, method, params string) []string {
	c.t.Helper()
	var locs []protocol.Location
	if protocol.Unmarshal(c.call(method, "{"+params+"}"), &locs) != nil {
		return nil // an error object while an index is not ready
	}
	files := make([]string, len(locs))
	for i, l := range locs {
		files[i] = relSlash(c.t, root, l.URI.FsPath())
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// references is locationsOf for textDocument/references without the
// declaration.
func (c *sessionClient) references(root, params string) []string {
	c.t.Helper()
	return c.locationsOf(root, protocol.MethodTextDocumentReferences, params+`,"context":{"includeDeclaration":false}`)
}

// renameFiles returns the files a rename edits, or the error it answers.
func (c *sessionClient) renameFiles(root, params, newName string) (files []string, message string) {
	c.t.Helper()
	raw := c.call(protocol.MethodTextDocumentRename, fmt.Sprintf(`{%s,"newName":%q}`, params, newName))
	var resp struct {
		Changes map[string]json.RawMessage `json:"changes"`
		Message string                     `json:"message"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err.Error()
	}
	for u := range resp.Changes {
		files = append(files, relSlash(c.t, root, uri.URI(u).FsPath()))
	}
	slices.Sort(files)
	return files, resp.Message
}

// symbolsNamed returns "path:name" for every workspace/symbol result under
// root whose name ends in name, sorted, duplicates kept.
func (c *sessionClient) symbolsNamed(root, name string) []string {
	c.t.Helper()
	raw := c.call(protocol.MethodWorkspaceSymbol, fmt.Sprintf(`{"query":%q}`, name))
	var symbols []struct {
		Name     string `json:"name"`
		Location struct {
			URI string `json:"uri"`
		} `json:"location"`
	}
	if json.Unmarshal(raw, &symbols) != nil {
		return nil
	}
	var out []string
	for _, s := range symbols {
		if strings.HasSuffix(s.Name, name) {
			out = append(out, relSlash(c.t, root, uri.URI(s.Location.URI).FsPath())+":"+s.Name)
		}
	}
	slices.Sort(out)
	return out
}

func relSlash(t *testing.T, root, path string) string {
	t.Helper()
	rel, err := filepath.Rel(root, path)
	if err != nil {
		t.Fatalf("rel %s: %v", path, err)
	}
	return filepath.ToSlash(rel)
}

const nestedLib = `package lib

// Greeter greets.
type Greeter interface {
	Hello() string
}

// Greet greets.
func Greet(name string) string { return name }
`

// nestedModules is a module with a nested one that replaces it, as
// cluster-api's test directory does.
var nestedModules = map[string]string{
	"go.mod":      "module example.com/root\n\ngo 1.26\n",
	"lib/lib.go":  nestedLib,
	"main.go":     "package main\n\nimport \"example.com/root/lib\"\n\nfunc main() { _ = lib.Greet(\"x\") }\n",
	"test/go.mod": "module example.com/root/test\n\ngo 1.26\n\nrequire example.com/root v0.0.0\n\nreplace example.com/root => ../\n",
	"test/framework/framework.go": `package framework

import "example.com/root/lib"

// English implements lib.Greeter.
type English struct{}

// Hello implements lib.Greeter.
func (English) Hello() string { return lib.Greet("hello") }

// New returns a Greeter.
func New() lib.Greeter { return English{} }
`,
	"test/use.go": `package test

import (
	"example.com/root/lib"
	"example.com/root/test/framework"
)

// Use uses both.
func Use() string { return lib.Greet(framework.New().Hello()) }
`,
}

// startModules writes files, prebuilds each module's index and starts a
// session on folders (slash-separated, relative to the returned root).
func startModules(t *testing.T, files map[string]string, modules, folders []string) (*sessionClient, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, files)
	for _, m := range modules {
		prebuildIndex(t, filepath.Join(root, filepath.FromSlash(m)))
	}
	c := newSessionClient(t)
	paths := make([]string, len(folders))
	for i, f := range folders {
		paths[i] = filepath.Join(root, filepath.FromSlash(f))
	}
	c.startFolders(paths...)
	return c, root
}

func (c *sessionClient) startFolders(folders ...string) {
	c.t.Helper()
	c.call(protocol.MethodInitialize, fmt.Sprintf(`{"capabilities":{},"workspaceFolders":%s}`, folderList(c.t, folders)))
	c.notify(protocol.MethodInitialized, `{}`)
}

func folderList(t *testing.T, folders []string) string {
	t.Helper()
	list := make([]protocol.WorkspaceFolder, len(folders))
	for i, f := range folders {
		list[i] = protocol.WorkspaceFolder{URI: uri.File(f), Name: filepath.Base(f)}
	}
	b, err := protocol.Marshal(list)
	if err != nil {
		t.Fatalf("marshal folders: %v", err)
	}
	return string(b)
}

// startNested starts a session on nestedModules' root with the nested
// module's test/use.go open and diagnosed.
func startNested(t *testing.T) (c *sessionClient, root, use string) {
	t.Helper()
	c, root = startModules(t, nestedModules, []string{".", "test"}, []string{"."})
	use = filepath.Join(root, "test", "use.go")
	c.open(use)
	c.awaitClean(use)
	return c, root, use
}

func TestSession_NestedModule_FilesResolveInTheirModule(t *testing.T) {
	c, root, use := startNested(t)

	onUse := positionParams(t, use, "lib.", "Greet")
	awaitLoaded(t, "references from both modules", func() bool {
		return slices.Equal(c.references(root, onUse), []string{"main.go", "test/framework/framework.go", "test/use.go"})
	})
}

func TestSession_NestedModule_ReferencesFromRootDeclaration(t *testing.T) {
	c, root, _ := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)

	awaitLoaded(t, "references from both modules", func() bool {
		return slices.Equal(c.references(root, positionParams(t, lib, "func ", "Greet")),
			[]string{"main.go", "test/framework/framework.go", "test/use.go"})
	})
}

func TestSession_NestedModule_UnsavedEditReachesDependentModule(t *testing.T) {
	c, root, use := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)
	c.awaitClean(lib)

	c.change(lib, 2, strings.Replace(nestedLib, "func Greet(name string) string { return name }", `func Greet(name int) string { return "" }`, 1))
	c.awaitDiagnostic(use, "as int value")

	c.change(lib, 3, nestedLib)
	c.awaitClean(use)
}

// A declaration added to a root package and saved is visible to the nested
// module, also through a package of its own that exposes root types.
func TestSession_NestedModule_SavedEditReachesDependentModule(t *testing.T) {
	c, root, use := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)

	added := strings.Replace(nestedLib, "Hello() string\n", "Hello() string\n\tBye() string\n", 1)
	c.save(lib, added)
	framework := filepath.Join(root, "test", "framework", "framework.go")
	c.open(framework)
	c.awaitDiagnostic(framework, "Bye")
	// The type error names Bye's type, so Bye itself resolved.
	c.change(use, 2, nestedModules["test/use.go"]+"\nvar _ int = framework.New().Bye\n")
	c.awaitDiagnostic(use, "func() string")
}

func TestSession_NestedModule_RenameCoversLoadedModules(t *testing.T) {
	c, root, use := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)
	want := []string{"lib/lib.go", "main.go", "test/framework/framework.go", "test/use.go"}

	for name, params := range map[string]string{
		"declaration": positionParams(t, lib, "func ", "Greet"),
		"nested use":  positionParams(t, use, "lib.", "Greet"),
	} {
		var files []string
		awaitLoaded(t, "a rename from the "+name, func() bool {
			files, _ = c.renameFiles(root, params, "Salute")
			return slices.Equal(files, want)
		})
	}
}

// The tests of a root package that the nested module depends on may import
// what that module never loads: the rename reads them in the root's session.
func TestSession_NestedModule_RenamePastTestOnlyImports(t *testing.T) {
	files := maps.Clone(nestedModules)
	maps.Copy(files, map[string]string{
		"client/client.go":     "package client\n\nimport \"example.com/root/lib\"\n\nfunc Say() string { return lib.Greet(\"c\") }\n",
		"client/in_test.go":    "package client\n\nimport (\n\t\"testing\"\n\n\t\"example.com/root/lib\"\n\t\"example.com/root/testutil\"\n)\n\nfunc TestSay(t *testing.T) { testutil.Check(t, lib.Greet(Say())) }\n",
		"testutil/testutil.go": "package testutil\n\nimport (\n\t\"testing\"\n\n\t\"example.com/root/lib\"\n)\n\nfunc Check(t *testing.T, got string) { t.Log(lib.Greet(got)) }\n",
		"test/client.go":       "package test\n\nimport \"example.com/root/client\"\n\nvar _ = client.Say\n",
	})
	c, root := startModules(t, files, []string{".", "test"}, []string{"."})
	use := filepath.Join(root, "test", "use.go")
	c.open(use)
	c.awaitClean(use)
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)

	tests := []struct {
		name, at, symbol string
		want             []string
	}{
		{"a function", "func ", "Greet", []string{
			"client/client.go", "client/in_test.go", "lib/lib.go", "main.go", "test/framework/framework.go",
			"test/use.go", "testutil/testutil.go",
		}},
		// A method can be used without being named, so every package is read.
		{"an interface method", "\t", "Hello", []string{"lib/lib.go", "test/framework/framework.go", "test/use.go"}},
	}
	for _, tt := range tests {
		var got []string
		var message string
		awaitLoaded(t, "an answer to renaming "+tt.name, func() bool {
			got, message = c.renameFiles(root, positionParams(t, lib, tt.at, tt.symbol), "Salute")
			return slices.Equal(got, tt.want) || strings.Contains(message, "has errors")
		})
		if !slices.Equal(got, tt.want) {
			t.Errorf("renaming %s edits %v, want %v (%s)", tt.name, got, tt.want, message)
		}
	}
}

// A rename must not leave out a module that has open files but could not be
// loaded.
func TestSession_NestedModule_RenameRefusedWhileAModuleFailedToLoad(t *testing.T) {
	files := map[string]string{
		"broken/go.mod": "module example.com/root/broken\n\ngo 1.26\n\nbogus directive\n",
		"broken/b.go":   "package broken\n",
	}
	for k, v := range nestedModules {
		files[k] = v
	}
	c, root := startModules(t, files, []string{"."}, []string{"."})
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)
	c.open(filepath.Join(root, "broken", "b.go"))

	awaitLoaded(t, "a refusal naming the module", func() bool {
		_, message := c.renameFiles(root, positionParams(t, lib, "func ", "Greet"), "Salute")
		return strings.Contains(message, "broken")
	})
}

func TestSession_NestedModule_ImplementationAcrossModules(t *testing.T) {
	c, root, use := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	framework := filepath.Join(root, "test", "framework", "framework.go")
	c.open(lib)
	c.open(framework)

	for _, tt := range []struct {
		name, params string
		want         []string
	}{
		{"interface", positionParams(t, lib, "type ", "Greeter"), []string{"test/framework/framework.go"}},
		{"interface method", positionParams(t, lib, "\t", "Hello"), []string{"test/framework/framework.go"}},
		{"implementer", positionParams(t, framework, "type ", "English"), []string{"lib/lib.go"}},
		{"implementing method", positionParams(t, framework, "(English) ", "Hello"), []string{"lib/lib.go"}},
	} {
		awaitLoaded(t, "the implementations of the "+tt.name, func() bool {
			return slices.Equal(c.locationsOf(root, protocol.MethodTextDocumentImplementation, tt.params), tt.want)
		})
	}

	// A call through the root interface is a reference to the nested
	// module's implementing method.
	awaitLoaded(t, "the interface call", func() bool {
		return slices.Contains(c.references(root, positionParams(t, framework, "(English) ", "Hello")), use[len(root)+1:])
	})
}

func TestSession_NestedModule_IncomingCallsAcrossModules(t *testing.T) {
	c, root, _ := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	c.open(lib)

	awaitLoaded(t, "callers in both modules", func() bool {
		var items []json.RawMessage
		raw := c.call(protocol.MethodTextDocumentPrepareCallHierarchy, "{"+positionParams(t, lib, "func ", "Greet")+"}")
		if json.Unmarshal(raw, &items) != nil || len(items) != 1 {
			return false
		}
		var calls []protocol.CallHierarchyIncomingCall
		raw = c.call(protocol.MethodCallHierarchyIncomingCalls, fmt.Sprintf(`{"item":%s}`, items[0]))
		if protocol.Unmarshal(raw, &calls) != nil {
			return false
		}
		var names []string
		for _, call := range calls {
			names = append(names, call.From.Name)
		}
		slices.Sort(names)
		return slices.Equal(names, []string{"Hello", "Use", "main"})
	})
}

func TestSession_NestedModule_WorkspaceSymbolCoversLoadedModules(t *testing.T) {
	c, root, _ := startNested(t)

	awaitLoaded(t, "symbols of both modules", func() bool {
		return slices.Equal(c.symbolsNamed(root, "Greet"), []string{"lib/lib.go:Greet"}) &&
			slices.Equal(c.symbolsNamed(root, "English"), []string{"test/framework/framework.go:English"})
	})
}

// twoModules are two unrelated modules opened as two workspace folders, and a
// third added later.
var twoModules = map[string]string{
	"a/go.mod": "module example.com/a\n\ngo 1.26\n",
	"a/a.go":   "package a\n\n// Alpha is used.\nfunc Alpha() {}\n\nvar _ = use\n",
	"a/use.go": "package a\n\nfunc use() { Alpha() }\n",
	"b/go.mod": "module example.com/b\n\ngo 1.26\n",
	"b/b.go":   "package b\n\n// Beta is used.\nfunc Beta() {}\n\nvar _ = use\n",
	"b/use.go": "package b\n\nfunc use() { Beta() }\n",
	"c/go.mod": "module example.com/c\n\ngo 1.26\n",
	"c/c.go":   "package c\n\n// Gamma exists.\nfunc Gamma() {}\n",
}

func TestSession_WorkspaceFolders_UnrelatedModules(t *testing.T) {
	c, root := startModules(t, twoModules, []string{"a", "b", "c"}, []string{"a", "b"})

	for _, name := range []string{"Alpha", "Beta"} {
		dir := strings.ToLower(name[:1])
		path := filepath.Join(root, dir, dir+".go")
		c.open(path)
		c.awaitClean(path)
		awaitLoaded(t, "a reference to "+name, func() bool {
			return slices.Equal(c.references(root, positionParams(t, path, "func ", name)), []string{dir + "/use.go"})
		})
	}
	awaitLoaded(t, "symbols of both folders", func() bool {
		return len(c.symbolsNamed(root, "Alpha")) == 1 && len(c.symbolsNamed(root, "Beta")) == 1
	})
	if got := c.symbolsNamed(root, "Gamma"); len(got) != 0 {
		t.Errorf("symbols of a folder that was never added = %v", got)
	}

	change := func(added, removed []string) {
		c.notify(protocol.MethodWorkspaceDidChangeWorkspaceFolders, fmt.Sprintf(
			`{"event":{"added":%s,"removed":%s}}`, folderList(t, added), folderList(t, removed)))
	}
	third := filepath.Join(root, "c")
	change([]string{third}, nil)
	awaitLoaded(t, "symbols of the added folder", func() bool { return len(c.symbolsNamed(root, "Gamma")) == 1 })

	change(nil, []string{third})
	awaitLoaded(t, "the removed folder's symbols gone", func() bool { return len(c.symbolsNamed(root, "Gamma")) == 0 })
}

// A nested module the root replaces to a directory of its own, the layout of
// cluster-api's api directory, is a dependency of the root and a workspace of
// its own: its files are diagnosed.
func TestSession_NestedModule_ReplacedChildFilesAreDiagnosed(t *testing.T) {
	c, root := startModules(t, map[string]string{
		"go.mod":         "module example.com/root\n\ngo 1.26\n\nrequire example.com/root/api v0.0.0\n\nreplace example.com/root/api => ./api\n",
		"main.go":        "package main\n\nimport \"example.com/root/api/types\"\n\nfunc main() { _ = types.Name() }\n",
		"api/go.mod":     "module example.com/root/api\n\ngo 1.26\n",
		"api/types/t.go": "package types\n\n// Name names.\nfunc Name() string { return \"api\" }\n",
	}, []string{".", "api"}, []string{"."})
	main := filepath.Join(root, "main.go")
	declared := filepath.Join(root, "api", "types", "t.go")
	c.open(main)
	c.awaitClean(main)

	c.open(declared)
	c.awaitClean(declared)
	c.change(declared, 2, "package types\n\n// Name names.\nfunc Name() string { return 1 }\n")
	c.awaitDiagnostic(declared, "cannot use 1")
	c.change(declared, 3, "package types\n\n// Name names.\nfunc Name() int { return 1 }\n\nfunc broken() { undefined() }\n")
	c.awaitDiagnostic(declared, "undefined")
}
