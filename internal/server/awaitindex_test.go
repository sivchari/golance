package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
)

const awaitDep = `// Package dep has what main uses.
package dep

// Shape has an area.
type Shape interface{ Area() int }

// Square is a square.
type Square struct{ Side int }

// Area returns the square's area.
func (s Square) Area() int { return s.Side * s.Side }

// New returns a square.
func New(side int) Square { return Square{Side: side} }
`

const awaitMain = `package main

import "example.com/await/dep"

var _ dep.Square

func use(n int) {}

func total(s dep.Shape) int { return s.Area() }

func main() {
	v := dep.New(1)
	use(v.Side)
	use(v.Area())
	use(total(v))
}
`

const awaitOther = `package other

import "example.com/await/dep"

// Use reads a square.
func Use(s dep.Square) int { return s.Side + s.Area() }
`

const awaitBroken = `package broken

func f() { _ = New(1) }
`

// awaitFixture is a cold start on a workspace whose requests need the index.
type awaitFixture struct {
	coldFixture
	broken string
}

func newAwaitFixture(t *testing.T) *awaitFixture {
	t.Helper()
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/await\n\ngo 1.26\n")
	f := &awaitFixture{coldFixture: coldFixture{
		root: root,
		dep:  writeModuleFile(t, root, "dep/dep.go", awaitDep),
		main: writeModuleFile(t, root, "main.go", awaitMain),
	}}
	writeModuleFile(t, root, "other/other.go", awaitOther)
	f.broken = writeModuleFile(t, root, "broken/broken.go", awaitBroken)
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	f.s = newWorkspaceOnlyServerAt(t, root, snap)
	openDoc(t, f.s, f.main, awaitMain)
	f.s.buildingCold.Store(true)
	f.s.indexBuild.begin()
	return f
}

// on returns the position in main.go of the occurrence-th identifier name.
func (f *awaitFixture) on(t *testing.T, name string, occurrence int) protocol.TextDocumentPositionParams {
	t.Helper()
	return protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(f.main)},
		Position:     identPositionIn(t, f.main, []byte(awaitMain), name, occurrence),
	}
}

type serverRequest func(context.Context) (any, error)

func requestOf(t *testing.T, handler func(context.Context, json.RawMessage) (any, error), params any) serverRequest {
	t.Helper()
	raw := mustMarshal(t, params)
	return func(ctx context.Context) (any, error) { return handler(ctx, raw) }
}

// indexRequests are the requests only the index answers in full.
func indexRequests(t *testing.T, f *awaitFixture) map[string]serverRequest {
	t.Helper()
	s := f.s
	references := func(name string) serverRequest {
		return requestOf(t, s.handleReferences, &protocol.ReferenceParams{TextDocumentPositionParams: f.on(t, name, 1)})
	}
	prepareCalls := requestOf(t, s.handlePrepareCallHierarchy, &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: f.on(t, "New", 1)})
	prepareShape := requestOf(t, s.handlePrepareTypeHierarchy, &protocol.TypeHierarchyPrepareParams{TextDocumentPositionParams: f.on(t, "Shape", 1)})
	prepareSquare := requestOf(t, s.handlePrepareTypeHierarchy, &protocol.TypeHierarchyPrepareParams{TextDocumentPositionParams: f.on(t, "Square", 1)})
	brokenAt := identPositionIn(t, f.broken, []byte(awaitBroken), "New", 1)
	return map[string]serverRequest{
		"references of a field":  references("Side"),
		"references of a method": references("Area"),
		"implementation": requestOf(t, s.handleImplementation, &protocol.ImplementationParams{
			TextDocumentPositionParams: f.on(t, "Shape", 1),
		}),
		"workspace symbol":       requestOf(t, s.handleWorkspaceSymbol, &protocol.WorkspaceSymbolParams{Query: "Square"}),
		"prepare call hierarchy": prepareCalls,
		"incoming calls": func(ctx context.Context) (any, error) {
			return onPrepared(ctx, prepareCalls, func(items []protocol.CallHierarchyItem) (any, error) {
				return requestOf(t, s.handleIncomingCalls, &protocol.CallHierarchyIncomingCallsParams{Item: items[0]})(ctx)
			})
		},
		"outgoing calls": func(ctx context.Context) (any, error) {
			prepare := requestOf(t, s.handlePrepareCallHierarchy, &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: f.on(t, "main", 2)})
			return onPrepared(ctx, prepare, func(items []protocol.CallHierarchyItem) (any, error) {
				return requestOf(t, s.handleOutgoingCalls, &protocol.CallHierarchyOutgoingCallsParams{Item: items[0]})(ctx)
			})
		},
		"prepare type hierarchy": prepareShape,
		"subtypes": func(ctx context.Context) (any, error) {
			return onPrepared(ctx, prepareShape, func(items []protocol.TypeHierarchyItem) (any, error) {
				return requestOf(t, s.handleTypeHierarchySubtypes, &protocol.TypeHierarchySubtypesParams{Item: items[0]})(ctx)
			})
		},
		"supertypes": func(ctx context.Context) (any, error) {
			return onPrepared(ctx, prepareSquare, func(items []protocol.TypeHierarchyItem) (any, error) {
				return requestOf(t, s.handleTypeHierarchySupertypes, &protocol.TypeHierarchySupertypesParams{Item: items[0]})(ctx)
			})
		},
		"prepare rename": requestOf(t, s.handlePrepareRename, &protocol.PrepareRenameParams{TextDocumentPositionParams: f.on(t, "Side", 1)}),
		"rename":         requestOf(t, s.handleRename, &protocol.RenameParams{TextDocumentPositionParams: f.on(t, "Side", 1), NewName: "Edge"}),
		"type definition": requestOf(t, s.handleTypeDefinition, &protocol.TypeDefinitionParams{
			TextDocumentPositionParams: f.on(t, "v", 1),
		}),
		"add import": requestOf(t, s.handleCodeAction, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(f.broken)},
			Range:        protocol.Range{Start: brokenAt, End: brokenAt},
			Context: protocol.CodeActionContext{
				Only:        []protocol.CodeActionKind{protocol.CodeActionKindQuickFix},
				Diagnostics: []protocol.Diagnostic{{Range: protocol.Range{Start: brokenAt, End: brokenAt}, Message: protocol.String("undefined: New")}},
			},
		}),
	}
}

// onPrepared runs next on what prepare returns, as a client walking a
// hierarchy does.
func onPrepared[T any](ctx context.Context, prepare serverRequest, next func([]T) (any, error)) (any, error) {
	result, err := prepare(ctx)
	// A client that canceled asks for nothing further.
	if failed := cmp.Or(err, ctx.Err()); failed != nil {
		return nil, failed
	}
	items, ok := result.([]T)
	if !ok || len(items) == 0 {
		return nil, errors.New("prepare returned no item")
	}
	return next(items)
}

// empty reports whether a result holds nothing.
func empty(result any) bool {
	v := reflect.ValueOf(result)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	case reflect.Pointer:
		return v.IsNil()
	default:
		return false
	}
}

func TestRequests_DuringIndexBuild_WaitAndAnswerAsAfterwards(t *testing.T) {
	f := newAwaitFixture(t)
	requests := indexRequests(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()

	// What the client asks first is answered at once, from the sources of
	// what the file imports.
	hover := requestOf(t, f.s.handleHover, &protocol.HoverParams{TextDocumentPositionParams: f.on(t, "New", 1)})
	early, err := hover(ctx)
	if err != nil || empty(early) {
		t.Fatalf("hover without the index = %#v, %v, want the declaration", early, err)
	}

	type answer struct {
		name  string
		value any
		err   error
	}
	answers := make(chan answer, len(requests))
	for name, request := range requests {
		go func() {
			value, err := request(ctx)
			answers <- answer{name, value, err}
		}()
	}
	select {
	case a := <-answers:
		t.Fatalf("%s answered %#v, %v without the index", a.name, a.value, a.err)
	case <-time.After(coldGrace):
	}
	f.open(t)

	if after, err := hover(ctx); err != nil || !reflect.DeepEqual(early, after) {
		t.Errorf("hover once built = %#v, %v, want %#v as during the build", after, err, early)
	}
	during := make(map[string]any, len(requests))
	for range requests {
		a := <-answers
		if a.err != nil {
			t.Errorf("%s sent during the build: %v", a.name, a.err)
		}
		during[a.name] = a.value
	}
	for name, request := range requests {
		after, err := request(ctx)
		if err != nil || empty(after) {
			t.Errorf("%s once built = %#v, %v, want something", name, after, err)
		}
		if !reflect.DeepEqual(during[name], after) {
			t.Errorf("%s during the build = %#v, want %#v as once built", name, during[name], after)
		}
	}
}

func TestRequests_DuringIndexBuild_CanceledByTheClient(t *testing.T) {
	f := newAwaitFixture(t)
	requests := indexRequests(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type ended struct {
		name string
		err  error
	}
	done := make(chan ended, len(requests))
	for name, request := range requests {
		go func() {
			_, err := request(ctx)
			done <- ended{name, err}
		}()
	}
	select {
	case e := <-done:
		t.Fatalf("%s ended without the index: %v", e.name, e.err)
	case <-time.After(coldGrace):
	}
	cancel()
	for range requests {
		select {
		case e := <-done:
			// A request still checking its file finds nothing to say instead.
			if e.err != nil && !errors.Is(e.err, context.Canceled) {
				t.Errorf("%s canceled during the build: error = %v", e.name, e.err)
			}
		case <-time.After(patience):
			t.Fatal("a canceled request did not end")
		}
	}
}

func TestRequests_BuildEndedWithoutIndex_Fail(t *testing.T) {
	f := newAwaitFixture(t)
	requests := indexRequests(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := requests["references of a method"](ctx)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("answered %v without the index", err)
	case <-time.After(coldGrace):
	}
	f.s.giveUpOnIndexIfMissing(t.Context())
	if err := <-done; err == nil {
		t.Error("references after the build ended without an index: error = nil")
	}
	for _, name := range []string{"implementation", "workspace symbol", "rename"} {
		if _, err := requests[name](ctx); err == nil {
			t.Errorf("%s with no index to wait for: error = nil", name)
		}
	}
}
