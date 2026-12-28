package server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
)

// openScratch opens src, without its "<>" marker, as an unsaved file of the
// test module's greet package and returns its path and the marker's
// position.
func openScratch(t *testing.T, s *Server, root, src string) (string, protocol.Position) {
	t.Helper()
	path := filepath.Join(root, "greet", "zz_scratch.go")
	return path, openSource(t, s, path, src)
}

// openSource opens src, without its "<>" marker, as the unsaved content of
// path and returns the marker's position.
func openSource(t *testing.T, s *Server, path, src string) protocol.Position {
	t.Helper()
	offset := strings.Index(src, "<>")
	if offset < 0 {
		t.Fatal("source has no <> marker")
	}
	src = src[:offset] + src[offset+2:]
	if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: src},
	})); err != nil {
		t.Fatalf("handleDidOpen: %v", err)
	}
	pos, ok := overlay.UTF16PositionForByteOffset([]byte(src), offset)
	if !ok {
		t.Fatalf("no position for offset %d", offset)
	}
	return pos
}

func completionAt(t *testing.T, s *Server, path string, pos protocol.Position) (items []protocol.CompletionItem, incomplete bool) {
	t.Helper()
	result, err := s.handleCompletionWithData(context.Background(), mustMarshal(t, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     pos,
		},
	}))
	if err != nil {
		t.Fatalf("handleCompletion: %v", err)
	}
	switch r := result.(type) {
	case protocol.CompletionItemSlice:
		return r, false
	case *protocol.CompletionList:
		return r.Items, r.IsIncomplete
	}
	t.Fatalf("result = %#v", result)
	return nil, false
}

func itemLabeled(t *testing.T, items []protocol.CompletionItem, label string) *protocol.CompletionItem {
	t.Helper()
	i := slices.IndexFunc(items, func(it protocol.CompletionItem) bool { return it.Label == label })
	if i < 0 {
		t.Fatalf("no item %q among %d", label, len(items))
	}
	return &items[i]
}

const scratchCall = "package greet\n\nfunc scratchTake(n int, name string) {}\n\nfunc scratchUse() {\n\tscratchTa<>ke\n}\n"

func snippetClient() *protocol.InitializeParams {
	yes := true
	return &protocol.InitializeParams{
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Completion: &protocol.CompletionClientCapabilities{
					CompletionItem: &protocol.ClientCompletionItemOptions{
						SnippetSupport:       &yes,
						InsertReplaceSupport: &yes,
						PreselectSupport:     &yes,
					},
				},
			},
		},
	}
}

func TestHandleCompletion_SnippetClient(t *testing.T) {
	s, _, root := newTestServer(t)
	s.setCompletionClient(snippetClient())
	path, pos := openScratch(t, s, root, scratchCall)

	items, _ := completionAt(t, s, path, pos)
	item := itemLabeled(t, items, "scratchTake")

	edit, ok := item.TextEdit.(*protocol.InsertReplaceEdit)
	if !ok {
		t.Fatalf("TextEdit = %#v, want an insert/replace edit", item.TextEdit)
	}
	// Without the usePlaceholders setting, as in gopls.
	if want := "scratchTake(${1:})"; edit.NewText != want {
		t.Errorf("NewText = %q, want %q", edit.NewText, want)
	}
	if edit.Insert.End != pos || edit.Replace.End.Character != pos.Character+2 {
		t.Errorf("Insert = %+v, Replace = %+v, cursor %+v", edit.Insert, edit.Replace, pos)
	}
	if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Errorf("InsertTextFormat = %v, want snippet", item.InsertTextFormat)
	}
	if len(item.Data) == 0 {
		t.Error("item carries no resolve data")
	}
}

func TestHandleCompletion_PlainClient(t *testing.T) {
	s, _, root := newTestServer(t)
	path, pos := openScratch(t, s, root, scratchCall)

	items, _ := completionAt(t, s, path, pos)
	item := itemLabeled(t, items, "scratchTake")

	edit, ok := item.TextEdit.(*protocol.TextEdit)
	if !ok {
		t.Fatalf("TextEdit = %#v, want a plain edit", item.TextEdit)
	}
	if edit.NewText != "scratchTake" || edit.Range.End != pos {
		t.Errorf("edit = %+v, want the name ending at the cursor %+v", edit, pos)
	}
	if item.InsertTextFormat == protocol.InsertTextFormatSnippet {
		t.Error("snippet sent to a client without snippet support")
	}
}

func TestHandleCompletion_UsePlaceholdersSetting(t *testing.T) {
	const named, empty = "scratchTake(${1:n int}, ${2:name string})", "scratchTake(${1:})"
	cases := []struct {
		name, options, want string
	}{
		{"unset", "", empty},
		{"flat", `{"usePlaceholders": true}`, named},
		{"under gopls", `{"gopls": {"usePlaceholders": true}}`, named},
		{"hierarchical name", `{"ui.completion.usePlaceholders": true}`, named},
		{"gopls section wins", `{"usePlaceholders": true, "gopls": {"usePlaceholders": false}}`, empty},
		{"no calls", `{"completeFunctionCalls": false}`, "scratchTake"},
	}
	s, _, root := newTestServer(t)
	s.setCompletionClient(snippetClient())
	path, pos := openScratch(t, s, root, scratchCall)
	newText := func(t *testing.T) string {
		t.Helper()
		items, _ := completionAt(t, s, path, pos)
		edit, ok := itemLabeled(t, items, "scratchTake").TextEdit.(*protocol.InsertReplaceEdit)
		if !ok {
			t.Fatal("no insert/replace edit")
		}
		return edit.NewText
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s.applyInitializationOptions(protocol.LSPAny(tc.options))
			if got := newText(t); got != tc.want {
				t.Errorf("NewText = %q, want %q", got, tc.want)
			}
		})
	}

	// What a later configuration change applies.
	t.Run("changed afterwards", func(t *testing.T) {
		yes := true
		s.setEditorPreferences(featureSettings{usePlaceholders: &yes})
		if got := newText(t); got != named {
			t.Errorf("after setting it: NewText = %q, want %q", got, named)
		}
		s.setEditorPreferences(featureSettings{})
		if got := newText(t); got != empty {
			t.Errorf("after unsetting it: NewText = %q, want %q", got, empty)
		}
	})
}

func TestHandleCompletion_ItemKinds(t *testing.T) {
	s, _, root := newTestServer(t)
	s.setCompletionClient(snippetClient())
	path, pos := openScratch(t, s, root, "package greet\n\nfunc scratchUse() {\n\t<>\n}\n")
	items, _ := completionAt(t, s, path, pos)
	if got := itemLabeled(t, items, "return").Kind; got != protocol.CompletionItemKindKeyword {
		t.Errorf("return: kind = %v, want keyword", got)
	}

	path, pos = openScratch(t, s, root, "package greet\n\nfunc scratchUse(xs []int) {\n\txs.for<>\n}\n")
	items, _ = completionAt(t, s, path, pos)
	if got := itemLabeled(t, items, "for!").Kind; got != protocol.CompletionItemKindSnippet {
		t.Errorf("for!: kind = %v, want snippet", got)
	}
}

func TestHandleCompletion_ImportPaths(t *testing.T) {
	s, _, root := newTestServer(t)
	path, pos := openScratch(t, s, root, "package greet\n\nimport \"encoding/js<>\"\n")

	items, _ := completionAt(t, s, path, pos)
	// Not in the module's import graph: found by scanning the standard
	// library.
	itemLabeled(t, items, "encoding/json")
}

// An import path the module's files name but no package has is not offered.
func TestHandleCompletion_ImportPathOfNoPackage(t *testing.T) {
	s, root := newModuleServer(t, map[string]string{
		"a/a.go":      "package a\n",
		"broken/b.go": "package broken\n\nimport _ \"example.com/bare/nothing\"\n",
	})
	pos := openSource(t, s, writeModuleFile(t, root, "c/c.go", "package c\n"), "package c\n\nimport \"example.com/bare/<>\"\n")

	items, _ := completionAt(t, s, filepath.Join(root, "c", "c.go"), pos)
	itemLabeled(t, items, "example.com/bare/a")
	if slices.ContainsFunc(items, func(it protocol.CompletionItem) bool { return it.Label == "example.com/bare/nothing" }) {
		t.Error("offered example.com/bare/nothing, which no package has")
	}
}

// What a package deprecates is told however long its files take to read.
func TestHandleCompletion_DeprecationInALargePackage(t *testing.T) {
	files := map[string]string{
		"dep/z.go": "package dep\n\n// Old is old.\n//\n// Deprecated: use something else.\nfunc Old() {}\n",
		"c/c.go":   "package c\n",
	}
	// The files read before z.go hold megabytes that have to be parsed, since
	// they mention a deprecation.
	filler := "package dep\n\n" + strings.Repeat("// Deprecated: filler that has to be parsed.\n", 6000) + "func _() {}\n"
	for i := range 20 {
		files[fmt.Sprintf("dep/a%02d.go", i)] = filler
	}
	s, root := newModuleServer(t, files)
	// Without an index coming, dep is checked from source.
	s.giveUpOnIndexIfMissing(t.Context())
	params := snippetClient()
	params.Capabilities.TextDocument.Completion.CompletionItem.TagSupport = protocol.CompletionItemTagOptions{
		ValueSet: []protocol.CompletionItemTag{protocol.CompletionItemTagDeprecated},
	}
	s.setCompletionClient(params)
	path := filepath.Join(root, "c", "c.go")
	pos := openSource(t, s, path, "package c\n\nimport \"example.com/bare/dep\"\n\nfunc f() {\n\tdep.Ol<>\n}\n")

	items, _ := completionAt(t, s, path, pos)
	if item := itemLabeled(t, items, "Old"); !slices.Contains(item.Tags, protocol.CompletionItemTagDeprecated) {
		t.Errorf("dep.Old tags = %v, want deprecated", item.Tags)
	}
}

func TestHandleCompletion_DeprecatedStandardLibrary(t *testing.T) {
	s, _, root := newTestServer(t)
	params := snippetClient()
	params.Capabilities.TextDocument.Completion.CompletionItem.TagSupport = protocol.CompletionItemTagOptions{
		ValueSet: []protocol.CompletionItemTag{protocol.CompletionItemTagDeprecated},
	}
	s.setCompletionClient(params)
	path, pos := openScratch(t, s, root, "package greet\n\nimport \"strings\"\n\nfunc scratchUse() {\n\tstrings.Titl<>\n}\n")

	items, _ := completionAt(t, s, path, pos)
	if item := itemLabeled(t, items, "Title"); !slices.Contains(item.Tags, protocol.CompletionItemTagDeprecated) {
		t.Errorf("strings.Title tags = %v, want deprecated", item.Tags)
	}
}

func TestHandleCompletion_TruncatedListIsIncomplete(t *testing.T) {
	s, _, root := newTestServer(t)
	// syscall exports more names than one response carries.
	path, pos := openScratch(t, s, root, "package greet\n\nimport \"syscall\"\n\nfunc scratchUse() {\n\tsyscall.<>\n}\n")

	items, incomplete := completionAt(t, s, path, pos)
	if !incomplete || len(items) == 0 {
		t.Errorf("got %d items, incomplete=%v; want a truncated list marked incomplete", len(items), incomplete)
	}
}

func TestHandleCompletion_CappedUnimportedPackagesAreIncomplete(t *testing.T) {
	s, _, root := newTestServer(t)
	// More packages of the standard library start with "s" than are
	// offered without an import.
	path, pos := openScratch(t, s, root, "package greet\n\nfunc scratchUse() {\n\ts<>\n}\n")

	if _, incomplete := completionAt(t, s, path, pos); !incomplete {
		t.Error("list leaving out unimported packages is not marked incomplete")
	}
}

func TestHandleCompletion_Cancelled(t *testing.T) {
	s, _, root := newTestServer(t)
	path, pos := openScratch(t, s, root, scratchCall)
	// Check the package first, so that cancellation is met by completion.
	completionAt(t, s, path, pos)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.handleCompletion(ctx, mustMarshal(t, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     pos,
		},
	}))
	if err != nil && ctx.Err() == nil {
		t.Errorf("err = %v", err)
	}
}
