package server

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// completionPosition returns the LSP Position right after prefixThroughCursor
// (the file's original content up to and including the cursor) ends in
// text, the same "type this much, then ask for completion" shape the
// unimported-completion fixture (testdata/module/unimported/unimported.go)
// is written for.
func completionPosition(t *testing.T, text []byte, prefixThroughCursor string) protocol.Position {
	t.Helper()
	i := bytes.Index(text, []byte(prefixThroughCursor))
	if i < 0 {
		t.Fatalf("substring %q not found in fixture", prefixThroughCursor)
	}
	offset := i + len(prefixThroughCursor)
	pos, ok := overlay.UTF16PositionForByteOffset(text, offset)
	if !ok {
		t.Fatalf("UTF16PositionForByteOffset(%d) failed", offset)
	}
	return pos
}

func completionItemsAt(t *testing.T, s *Server, path string, text []byte, prefixThroughCursor string) protocol.CompletionItemSlice {
	t.Helper()
	pos := completionPosition(t, text, prefixThroughCursor)
	result, err := s.handleCompletion(context.Background(), mustMarshal(t, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     pos,
		},
	}))
	if err != nil {
		t.Fatalf("handleCompletion: %v", err)
	}
	items, ok := result.(protocol.CompletionItemSlice)
	if !ok {
		t.Fatalf("handleCompletion result = %#v, want protocol.CompletionItemSlice", result)
	}
	return items
}

// TestHandleCompletion_UnimportedPackagePrefix covers shape 1: typing a
// package name itself ("gre" for the workspace package "greet", not yet
// imported by testdata/module/unimported/unimported.go) surfaces an
// unimported candidate whose AdditionalTextEdits import it.
func TestHandleCompletion_UnimportedPackagePrefix(t *testing.T) {
	s, _, root := newTestServer(t)
	path := filepath.Join(root, "unimported", "unimported.go")
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	items := completionItemsAt(t, s, path, text, "var _ = gre")

	idx := -1
	for i := range items {
		if items[i].Label == "greet" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("completion results missing \"greet\"; got %d item(s): %+v", len(items), items)
	}
	got := items[idx]
	if got.Kind != protocol.CompletionItemKindModule {
		t.Errorf("greet item Kind = %v, want CompletionItemKindModule", got.Kind)
	}
	if len(got.AdditionalTextEdits) != 1 {
		t.Fatalf("greet item AdditionalTextEdits = %+v, want exactly one edit", got.AdditionalTextEdits)
	}
	if !strings.Contains(got.AdditionalTextEdits[0].NewText, `"example.com/servermod/greet"`) {
		t.Errorf("AdditionalTextEdits[0].NewText = %q, want it to import example.com/servermod/greet", got.AdditionalTextEdits[0].NewText)
	}
}

func TestHandleCompletion_DuringIndexBuild_DefersUnreadModuleTrees(t *testing.T) {
	const source = `package p

import metav1 "example.com/m/metadata"

type Object struct {
	metav1.TypeMeta
}

func f(err error) error { return err }
`
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName:              "module example.com/m\n\ngo 1.26\n",
		"p.go":                 source,
		"metadata/metadata.go": "package metadata\n\ntype TypeMeta struct{}\n",
	})
	ws := s.workspace()
	stdKey, build, _ := stdSettings(ws)
	std := newSourceTree(&stdKey, &build)
	close(std.done)
	ready := newSourceTree(&treeKey{module: "example.com/erready"}, &build)
	ready.byName = map[string][]string{
		"erready":   {"example.com/erready"},
		"metaready": {"example.com/erready/meta"},
	}
	close(ready.done)
	pending := newSourceTree(&treeKey{module: "example.com/erpending"}, &build)
	lib := &s.completions.std
	lib.mu.Lock()
	lib.index, lib.modules, lib.modulesOf = std, []*sourceTree{ready, pending}, weak.Make(ws.snap)
	lib.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := paths["p.go"]
	request := func(prefix string) (any, error) {
		return s.handleCompletion(ctx, mustMarshal(t, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
				Position:     completionPosition(t, []byte(source), prefix),
			},
		}))
	}
	for _, tc := range []struct{ prefix, first, ready string }{
		{"return er", "err", "erready"},
		{"\tme", "metav1", "metaready"},
	} {
		answer, err := request(tc.prefix)
		list, ok := answer.(*protocol.CompletionList)
		if err != nil || ctx.Err() != nil || !ok || !list.IsIncomplete || len(list.Items) == 0 || list.Items[0].Label != tc.first {
			t.Fatalf("completion at %q during indexing = %#v, %v (context: %v)", tc.prefix, answer, err, ctx.Err())
		}
		itemLabeled(t, list.Items, tc.ready)
	}

	pending.byName = map[string][]string{"erpending": {"example.com/erpending"}}
	close(pending.done)
	s.status.arrived()
	answer, err := request("return er")
	items, ok := answer.(protocol.CompletionItemSlice)
	if err != nil || !ok {
		t.Fatalf("completion after indexing = %#v, %v", answer, err)
	}
	itemLabeled(t, items, "erpending")
}

// TestHandleCompletion_UnimportedMemberSelector covers shape 2: typing
// "fmt.Sp" where fmt is not imported surfaces fmt's exported Sp-prefixed
// members (Sprintf, ...), each carrying the edit that imports "fmt".
func TestHandleCompletion_UnimportedMemberSelector(t *testing.T) {
	s, _, root := newTestServer(t)
	path := filepath.Join(root, "unimported", "unimported.go")
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	items := completionItemsAt(t, s, path, text, "fmt.Sp")

	idx := -1
	for i := range items {
		if items[i].Label == "Sprintf" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("completion results missing \"Sprintf\"; got %d item(s): %+v", len(items), items)
	}
	got := items[idx]
	if len(got.AdditionalTextEdits) != 1 {
		t.Fatalf("Sprintf item AdditionalTextEdits = %+v, want exactly one edit", got.AdditionalTextEdits)
	}
	if !strings.Contains(got.AdditionalTextEdits[0].NewText, `"fmt"`) {
		t.Errorf("AdditionalTextEdits[0].NewText = %q, want it to import fmt", got.AdditionalTextEdits[0].NewText)
	}
	for i := range items {
		if items[i].Label == "Println" {
			t.Errorf("completion results contain \"Println\", want it filtered out (does not match prefix Sp)")
		}
	}
}

// TestHandleCompletion_NoUnimportedContextIsNoOp checks that a cursor
// position ordinary (in-scope) completion already fully handles — a
// selector on an already-imported package — is untouched by
// appendUnimportedCompletions: no duplicate "greet" package item, no
// AdditionalTextEdits attached to anything, and no error.
func TestHandleCompletion_NoUnimportedContextIsNoOp(t *testing.T) {
	s, _, root := newTestServer(t)
	path := filepath.Join(root, "depuse", "depuse.go")
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	// depuse.go already imports "strings"; completing "strings.Bui" is an
	// entirely ordinary, already-imported selector completion.
	items := completionItemsAt(t, s, path, text, "strings.Bui")

	found := false
	for i := range items {
		if items[i].Label == "Builder" {
			found = true
			if len(items[i].AdditionalTextEdits) != 0 {
				t.Errorf("Builder item AdditionalTextEdits = %+v, want none (already imported)", items[i].AdditionalTextEdits)
			}
		}
	}
	if !found {
		t.Fatalf("completion results missing \"Builder\"; got %d item(s): %+v", len(items), items)
	}
}

// TestUnimportedMemberItems_ImportErrorIsLogged pins the M9 fix at
// handlers_completion_unimported.go's own candidate-resolution loop: an
// ImportFrom failure used to be indistinguishable from "this candidate's
// exported members just don't match the typed prefix" — both silently
// `continue`d, so a genuinely broken candidate (its export data
// undecodable, not merely lacking the wanted member) never left any trace
// once the loop ran out of candidates. It registers a package name whose
// only candidate import path resolves to nothing real, so ImportFrom fails
// for that reason rather than a missing member, and checks the failure
// reaches s.logger.
func TestUnimportedMemberItems_ImportErrorIsLogged(t *testing.T) {
	s, _, root := newTestServer(t)
	var logBuf bytes.Buffer
	s.logger = log.New(&logBuf, "", 0)

	ws := s.workspace()
	if ws == nil {
		t.Fatal("s.workspace() = nil, want a populated workspace")
	}
	const bogusSelector = "doesnotexistpkg"
	ws.pkgNameIndex[bogusSelector] = []string{"example.com/servermod/doesnotexistpkg"}

	path := filepath.Join(root, "greet", "greet.go")
	cf := s.checkedFile(context.Background(), uri.File(path), protocol.Position{})
	if !cf.ok {
		t.Fatalf("checkedFile(%s) ok=false, want a resolvable checked package", path)
	}

	uctx := langfeat.UnimportedContext{Selector: bogusSelector, Prefix: ""}
	items, _ := s.unimportedMembers(context.Background(), ws, cf, uctx)
	if items != nil {
		t.Errorf("unimportedMembers = %+v, want nil (the only candidate import path does not exist)", items)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, bogusSelector) {
		t.Errorf("log output = %q, want it to mention selector %q", logged, bogusSelector)
	}
	if !strings.Contains(logged, "example.com/servermod/doesnotexistpkg") {
		t.Errorf("log output = %q, want it to name the failing candidate import path", logged)
	}
}

// TestHandleCompletion_UnimportedPackageNamedInScope checks that a package is
// not offered under a name the cursor already sees, even where that name
// itself cannot be used.
func TestHandleCompletion_UnimportedPackageNamedInScope(t *testing.T) {
	for _, tt := range []struct {
		name, declare string
		want          bool
	}{
		{name: "free name", declare: "other := 1\n\t_ = other", want: true},
		{name: "name of a variable", declare: "greet := 1\n\t_ = greet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _, root := newTestServer(t)
			path := filepath.Join(root, "unimported", "unimported.go")
			text := "package unimported\n\nfunc f() {\n\t" + tt.declare + "\n\tvar x gree\n}\n"
			didOpenFile(t, s, path, text)

			items := completionItemsAt(t, s, path, []byte(text), "var x gree")
			got := slices.ContainsFunc(items, func(item protocol.CompletionItem) bool {
				return item.Label == "greet" && item.Kind == protocol.CompletionItemKindModule
			})
			if got != tt.want {
				t.Errorf("package greet offered = %v, want %v, in %+v", got, tt.want, items)
			}
		})
	}
}

// TestHandleCompletion_NewerThanTheFile checks that what the standard library
// got after the file's Go version is not offered, whether or not the file
// imports its package yet.
func TestHandleCompletion_NewerThanTheFile(t *testing.T) {
	const (
		old      = "//go:build go1.19\n\n"
		imports  = "import (\n\t\"strings\"\n\t\"time\"\n)\n\nvar _ time.Time\n\n"
		function = "func f() {\n\tstrings.CutPre\n}\n"
	)
	for _, tt := range []struct {
		name, constraint, body, cursor, label string
		want                                  bool
	}{
		{name: "new enough file", body: imports + function, cursor: "\tstrings.CutPre", label: "CutPrefix", want: true},
		{name: "function", constraint: old, body: imports + function, cursor: "\tstrings.CutPre", label: "CutPrefix"},
		{name: "method", constraint: old, body: imports + "func f(t time.Time) {\n\tt.Comp\n}\n", cursor: "t.Comp", label: "Compare"},
		{name: "package not imported yet", constraint: old, body: "var _ = strings.CutPre\n", cursor: "strings.CutPre", label: "CutPrefix"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _, root := newTestServer(t)
			path := filepath.Join(root, "unimported", "unimported.go")
			text := tt.constraint + "package unimported\n\n" + tt.body
			didOpenFile(t, s, path, text)

			items := completionItemsAt(t, s, path, []byte(text), tt.cursor)
			got := slices.ContainsFunc(items, func(item protocol.CompletionItem) bool { return item.Label == tt.label })
			if got != tt.want {
				t.Errorf("%s offered = %v, want %v, in %+v", tt.label, got, tt.want, items)
			}
		})
	}
}
