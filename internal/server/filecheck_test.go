package server

import (
	"context"
	"encoding/json"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/typecheck"
)

// unitHold is an importer that, while held, stops a check of a whole unit,
// the only one that prefetches its imports.
type unitHold struct {
	types.ImporterFrom
	held     *atomic.Bool
	released <-chan struct{}
}

func (h unitHold) Prefetch(ctx context.Context, _ []string) {
	if !h.held.Load() {
		return
	}
	select {
	case <-h.released:
	case <-ctx.Done():
	}
}

// noExports has no export data, for a module that imports nothing.
type noExports struct{}

func (noExports) ExportData(string) ([]byte, bool, error) { return nil, false, nil }

// TestRequests_EditedFileAnsweredWhileTheUnitCheckIsHeld asserts that the
// requests about an edited file do not wait for the check of its package.
func TestRequests_EditedFileAnsweredWhileTheUnitCheckIsHeld(t *testing.T) {
	root := writeModule(t, map[string]string{
		"go.mod": "module example.com/p\n\ngo 1.26\n",
		"a.go":   "package p\n\nfunc A() int {\n\ttotal := Sum(1, 2)\n\treturn total\n}\n",
		"b.go":   "package p\n\n// Sum adds.\nfunc Sum(a, b int) int { return a + b }\n",
	})
	path := filepath.Join(root, "a.go")
	s, snap, _ := newPublishingServer(t, root)
	s.setHintsEnabled(map[langfeat.HintKind]bool{langfeat.ParameterNames: true})
	openFromDisk(t, s, path)

	ws := s.workspace()
	ws.engine.Stop()
	ws.engine.Wait()
	held, released := &atomic.Bool{}, make(chan struct{})
	cache := typecheck.NewCache()
	ws.engine = check.New(check.NewGraphSource(snap, s.overlay), s.overlay, func(context.Context) types.ImporterFrom {
		return unitHold{ImporterFrom: typecheck.NewImporter(token.NewFileSet(), nil, noExports{}, cache), held: held, released: released}
	}, check.Options{Limits: &check.Limits{EarlyBytes: 1}, OnResult: s.publishDiagnostics})
	engine := ws.engine
	t.Cleanup(func() {
		close(released)
		engine.Stop()
		engine.Wait()
	})
	if _, err := engine.Get(context.Background(), path); err != nil {
		t.Fatalf("Get: %v", err)
	}

	held.Store(true)
	editDoc(t, s, path, 2, "package p\n\nfunc A() int {\n\ttotal := Sum(1, 2)\n\t_ = Sum(total, total)\n\treturn total\n}\n")

	document := protocol.TextDocumentIdentifier{URI: uri.File(path)}
	at := func(line, character uint32) protocol.TextDocumentPositionParams {
		return protocol.TextDocumentPositionParams{TextDocument: document, Position: protocol.Position{Line: line, Character: character}}
	}
	requests := []struct {
		name    string
		handle  func(context.Context, json.RawMessage) (any, error)
		params  any
		contain string
	}{
		{"hover", s.handleHover, &protocol.HoverParams{TextDocumentPositionParams: at(4, 5)}, "Sum adds"},
		{"signature help", s.handleSignatureHelp, &protocol.SignatureHelpParams{TextDocumentPositionParams: at(4, 9)}, "Sum(a int, b int)"},
		{"completion", s.handleCompletionWithData, &protocol.CompletionParams{TextDocumentPositionParams: at(5, 10)}, `"total"`},
		{"semantic tokens", s.handleSemanticTokensFull, &protocol.SemanticTokensParams{TextDocument: document}, `"data":[`},
		{"inlay hints", s.handleInlayHint, &protocol.InlayHintParams{TextDocument: document, Range: protocol.Range{End: protocol.Position{Line: 7}}}, "a:"},
		{"definition of a local", s.handleDefinition, &protocol.DefinitionParams{TextDocumentPositionParams: at(4, 10)}, `"line":3`},
		{"definition in another file", s.handleDefinition, &protocol.DefinitionParams{TextDocumentPositionParams: at(4, 5)}, "b.go"},
		{"type definition", s.handleTypeDefinition, &protocol.TypeDefinitionParams{TextDocumentPositionParams: at(4, 10)}, "builtin.go"},
		{"highlight", s.handleDocumentHighlight, &protocol.DocumentHighlightParams{TextDocumentPositionParams: at(4, 10)}, `"range"`},
	}
	for _, r := range requests {
		t.Run(r.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			result, err := r.handle(ctx, mustMarshal(t, r.params))
			if err != nil || ctx.Err() != nil {
				t.Fatalf("err = %v, ctx err = %v", err, ctx.Err())
			}
			got, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if !strings.Contains(string(got), r.contain) {
				t.Errorf("answer = %s, want it to contain %q", got, r.contain)
			}
		})
	}
}
