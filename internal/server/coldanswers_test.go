package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

const coldDep = `// Package dep is imported by the package under test.
package dep

// T is a value.
type T struct{ N int }

// New returns a [T].
func New(size int) T { return T{N: size} }
`

const coldMain = `package main

import "example.com/cold/dep"

func use(n int) {}

func main() {
	v := dep.New(1)
	use(v.N)
	local := 2
	use(local)
}

type box struct{ inner dep.T }
`

// coldGrace is how long an answer that must wait for the index is watched for
// arriving anyway.
const coldGrace = time.Second

// coldFixture is a Server without its index yet: either one is being built,
// and the imports of main.go come from their sources, or an existing one is
// still being opened, and they cannot be had.
type coldFixture struct {
	s         *Server
	root      string
	main, dep string
	building  bool
}

// coldStates are the ways a server can be without its index.
var coldStates = []struct {
	name    string
	fixture func(*testing.T) coldFixture
}{
	{"index being opened", newOpeningFixture},
	{"index being built", newColdFixture},
}

// newColdFixture is in a cold build.
func newColdFixture(t *testing.T) coldFixture {
	t.Helper()
	return newIndexlessFixture(t, true)
}

// newOpeningFixture waits for an index that another session holds, or that is
// cloned from a sibling checkout.
func newOpeningFixture(t *testing.T) coldFixture {
	t.Helper()
	return newIndexlessFixture(t, false)
}

func newIndexlessFixture(t *testing.T, building bool) coldFixture {
	t.Helper()
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/cold\n\ngo 1.26\n")
	f := coldFixture{
		root:     root,
		building: building,
		dep:      writeModuleFile(t, root, "dep/dep.go", coldDep),
		main:     writeModuleFile(t, root, "main.go", coldMain),
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	f.s = newWorkspaceOnlyServerAt(t, root, snap)
	openDoc(t, f.s, f.main, coldMain)
	// As buildIndex does once it has found no index to open.
	f.s.buildingCold.Store(building)
	f.s.indexBuild.begin()
	// The check every request starts from is done before any is timed.
	if cf := f.s.checkedFile(t.Context(), uri.File(f.main), protocol.Position{}); !cf.ok || cf.cp.Partial() == building {
		t.Fatalf("checkedFile = ok %v, want a package partial only with the index being opened", cf.ok)
	}
	return f
}

// expect is answer for a request that waits for the index if waits says so.
// One answered during a cold build must also answer then as it does once the
// index is open.
func (f coldFixture) expect(t *testing.T, waits bool, request func(context.Context) (any, error)) any {
	t.Helper()
	if waits || !f.building {
		return f.answer(t, waits, request)
	}
	early := f.answer(t, false, request)
	f.open(t)
	if after := f.answer(t, false, request); !reflect.DeepEqual(early, after) {
		t.Errorf("answer while the index is built = %+v, want %+v as once it is open", early, after)
	}
	return early
}

// open builds the index and installs it, as the end of a cold build does.
func (f coldFixture) open(t *testing.T) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	snap := f.s.workspace().snap
	relative := RelativeIndexPaths(f.root)
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: relative})); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	f.s.installWarmIndex(&indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)})
}

// at returns the position in main.go of the text following before.
func (f coldFixture) at(t *testing.T, before, text string) protocol.TextDocumentPositionParams {
	t.Helper()
	i := strings.Index(coldMain, before+text)
	if i < 0 {
		t.Fatalf("main.go does not contain %q", before+text)
	}
	line, col := lineColForByteOffset([]byte(coldMain), i+len(before))
	return protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(f.main)},
		Position:     protocol.Position{Line: line - 1, Character: col - 1},
	}
}

// answer runs request and returns its result. With waits set, the request
// must not return until the index is open, which answer then does; otherwise
// it must return without one.
func (f coldFixture) answer(t *testing.T, waits bool, request func(context.Context) (any, error)) any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	type result struct {
		value any
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := request(ctx)
		done <- result{value, err}
	}()
	if waits {
		select {
		case r := <-done:
			t.Fatalf("answered %+v, %v before the index was open", r.value, r.err)
		case <-time.After(coldGrace):
		}
		f.open(t)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("request: %v", r.err)
	}
	return r.value
}

func (f coldFixture) hover(t *testing.T, at protocol.TextDocumentPositionParams) func(context.Context) (any, error) {
	t.Helper()
	params := mustMarshal(t, &protocol.HoverParams{TextDocumentPositionParams: at})
	return func(ctx context.Context) (any, error) { return f.s.handleHover(ctx, params) }
}

// hoverResult returns what a hover result says.
func hoverResult(t *testing.T, result any) string {
	t.Helper()
	h, ok := result.(*protocol.Hover)
	if !ok {
		t.Fatalf("hover = %T, want *protocol.Hover", result)
	}
	content, ok := h.Contents.(*protocol.MarkupContent)
	if !ok {
		t.Fatalf("hover contents = %T, want *protocol.MarkupContent", h.Contents)
	}
	return content.Value
}

func TestHandleHover_ColdBuild(t *testing.T) {
	tests := []struct {
		name, before, text string
		waits              bool
		want               string
	}{
		{name: "known type", before: "use(", text: "local)", want: "var local int"},
		{name: "type of an import", before: "\t", text: "v :=", waits: true, want: "var v dep.T"},
		{name: "nothing without the import", before: "dep.", text: "New", waits: true, want: "func dep.New(size int) dep.T"},
		{name: "field through an import", before: "use(v.", text: "N)", waits: true, want: "field N int"},
		// The declaration is written from the source, its layout needs the type.
		{name: "layout holding an import's type", before: "type ", text: "box", waits: true, want: "size=8"},
	}
	// A cold build has every import from source, so nothing waits for it.
	for _, state := range coldStates {
		for _, tt := range tests {
			t.Run(state.name+"/"+tt.name, func(t *testing.T) {
				f := state.fixture(t)
				got := hoverResult(t, f.expect(t, tt.waits && !f.building, f.hover(t, f.at(t, tt.before, tt.text))))
				if !strings.Contains(got, tt.want) {
					t.Errorf("hover = %q, want it to contain %q", got, tt.want)
				}
			})
		}
	}
}

// Nothing to hover is known without the index.
func TestHandleHover_ColdBuildNothingThere(t *testing.T) {
	for _, state := range coldStates {
		t.Run(state.name, func(t *testing.T) {
			f := state.fixture(t)
			if got := f.expect(t, false, f.hover(t, f.at(t, "", "func main"))); got != (*protocol.Hover)(nil) && got != nil {
				t.Errorf("hover on a keyword = %+v, want nothing", got)
			}
		})
	}
}

// A request canceled while it waits ends with its own error.
func TestHandleHover_ColdBuildCanceled(t *testing.T) {
	tests := []struct {
		name    string
		fixture func(*testing.T) coldFixture
		request func(*testing.T, coldFixture) func(context.Context) (any, error)
	}{
		{"hover, index being opened", newOpeningFixture, func(t *testing.T, f coldFixture) func(context.Context) (any, error) {
			return f.hover(t, f.at(t, "\t", "v :="))
		}},
		{"type definition in an import, index being built", newColdFixture, func(t *testing.T, f coldFixture) func(context.Context) (any, error) {
			params := mustMarshal(t, &protocol.TypeDefinitionParams{TextDocumentPositionParams: f.at(t, "use(", "v.N)")})
			return func(ctx context.Context) (any, error) { return f.s.handleTypeDefinition(ctx, params) }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), coldGrace)
			defer cancel()
			got, err := tt.request(t, f)(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("answer = %+v, %v; want the request's own error", got, err)
			}
		})
	}
}

// A build that ends with no index lets the waiting answers check from source.
func TestHandleHover_ColdBuildGivenUp(t *testing.T) {
	t.Run("index being opened", func(t *testing.T) {
		f := newOpeningFixture(t)
		request := f.hover(t, f.at(t, "\t", "v :="))
		done := make(chan any, 1)
		go func() {
			got, err := request(t.Context())
			if err != nil {
				t.Errorf("hover: %v", err)
			}
			done <- got
		}()
		select {
		case got := <-done:
			t.Fatalf("answered %+v while the index was still being built", got)
		case <-time.After(coldGrace):
		}
		f.s.giveUpOnIndexIfMissing(t.Context())
		select {
		case got := <-done:
			if text := hoverResult(t, got); !strings.Contains(text, "var v dep.T") {
				t.Errorf("hover = %q, want it to contain %q", text, "var v dep.T")
			}
		case <-time.After(patience):
			t.Fatal("hover still waits after the build gave up")
		}
	})
	t.Run("index being built", func(t *testing.T) {
		f := newColdFixture(t)
		request := f.hover(t, f.at(t, "\t", "v :="))
		early := hoverResult(t, f.answer(t, false, request))
		if !strings.Contains(early, "var v dep.T") {
			t.Errorf("hover = %q, want it to contain %q", early, "var v dep.T")
		}
		f.s.giveUpOnIndexIfMissing(t.Context())
		if after := hoverResult(t, f.answer(t, false, request)); after != early {
			t.Errorf("hover once the build gave up = %q, want %q as before", after, early)
		}
	})
}

func TestHandleSignatureHelp_ColdBuild(t *testing.T) {
	tests := []struct {
		name, before, text string
		waits              bool
		want               string
	}{
		{name: "known signature", before: "use(", text: "v.N)", want: "use(n int)"},
		{name: "signature of an import", before: "dep.New(", text: "1)", waits: true, want: "New(size int) dep.T"},
		{name: "not in a call", before: "\t", text: "local :=", want: ""},
	}
	for _, state := range coldStates {
		for _, tt := range tests {
			t.Run(state.name+"/"+tt.name, func(t *testing.T) {
				f := state.fixture(t)
				params := mustMarshal(t, &protocol.SignatureHelpParams{TextDocumentPositionParams: f.at(t, tt.before, tt.text)})
				got := f.expect(t, tt.waits && !f.building, func(ctx context.Context) (any, error) {
					return f.s.handleSignatureHelp(ctx, params)
				})
				var label string
				if help, ok := got.(*protocol.SignatureHelp); ok && help != nil && len(help.Signatures) > 0 {
					label = help.Signatures[0].Label
				}
				if label != tt.want {
					t.Errorf("signature = %q, want %q", label, tt.want)
				}
			})
		}
	}
}

func TestHandleCompletion_ColdBuild(t *testing.T) {
	tests := []struct {
		name, before, text string
		waits              bool
		label, detail      string
	}{
		{name: "known candidates", before: "use(lo", text: "cal)", label: "local", detail: "var local int"},
		{name: "candidate with a type of an import", before: "use(", text: "local)", waits: true, label: "v", detail: "var v dep.T"},
		{name: "members of a type of an import", before: "use(v.", text: "N)", waits: true, label: "N", detail: "field N int"},
		{name: "members of an import", before: "dep.", text: "New", waits: true, label: "New", detail: "func dep.New(size int) dep.T"},
	}
	for _, state := range coldStates {
		for _, tt := range tests {
			t.Run(state.name+"/"+tt.name, func(t *testing.T) {
				f := state.fixture(t)
				params := mustMarshal(t, &protocol.CompletionParams{TextDocumentPositionParams: f.at(t, tt.before, tt.text)})
				got := f.expect(t, tt.waits && !f.building, func(ctx context.Context) (any, error) {
					return f.s.handleCompletion(ctx, params)
				})
				var items protocol.CompletionItemSlice
				switch result := got.(type) {
				case protocol.CompletionItemSlice:
					items = result
				case *protocol.CompletionList:
					items = result.Items
				default:
					t.Fatalf("completion = %T, want the candidates", got)
				}
				details := make(map[string]string, len(items))
				for _, item := range items {
					detail, _ := item.Detail.Get()
					details[item.Label] = detail
				}
				if details[tt.label] != tt.detail {
					t.Errorf("detail of %s = %q, want %q (candidates %v)", tt.label, details[tt.label], tt.detail, details)
				}
			})
		}
	}
}

// A hint of an unknown type is left out instead of holding the others back.
func TestHandleInlayHint_ColdBuild(t *testing.T) {
	check := func(t *testing.T, f coldFixture) {
		end, _ := lineColForByteOffset([]byte(coldMain), len(coldMain))
		params := mustMarshal(t, &protocol.InlayHintParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(f.main)},
			Range:        protocol.Range{End: protocol.Position{Line: end - 1}},
		})
		hints := func() []string {
			got := f.answer(t, false, func(ctx context.Context) (any, error) { return f.s.handleInlayHint(ctx, params) })
			list, ok := got.([]protocol.InlayHint)
			if !ok {
				t.Fatalf("inlayHint = %T, want []protocol.InlayHint", got)
			}
			var labels []string
			for _, h := range list {
				label, ok := h.Label.(protocol.String)
				if !ok {
					t.Fatalf("hint label = %T, want protocol.String", h.Label)
				}
				labels = append(labels, string(label))
			}
			return labels
		}

		// A cold build has the import's types, so it leaves no hint out.
		without := "n: : int n:"
		if f.building {
			without = ": dep.T size: n: : int n:"
		}
		if got := strings.Join(hints(), " "); got != without {
			t.Errorf("hints without the index = %q, want %q", got, without)
		}
		f.open(t)
		if want, got := ": dep.T size: n: : int n:", strings.Join(hints(), " "); got != want {
			t.Errorf("hints once it is open = %q, want %q", got, want)
		}
	}
	for _, state := range coldStates {
		t.Run(state.name, func(t *testing.T) { check(t, state.fixture(t)) })
	}
}

// The documentation a completion candidate is resolved with, and the links in
// it, come from the sources until the index has them.
func TestHandleCompletionResolve_ColdBuild(t *testing.T) {
	f := newColdFixture(t)
	params := mustMarshal(t, &protocol.CompletionParams{TextDocumentPositionParams: f.at(t, "dep.", "New")})
	listed := f.answer(t, false, func(ctx context.Context) (any, error) { return f.s.handleCompletionWithData(ctx, params) })
	items, ok := listed.(protocol.CompletionItemSlice)
	if list, isList := listed.(*protocol.CompletionList); isList {
		items, ok = list.Items, true
	}
	i := slices.IndexFunc(items, func(item protocol.CompletionItem) bool { return item.Label == "New" })
	if !ok || i < 0 {
		t.Fatalf("completion = %+v, want New among them", listed)
	}
	item := mustMarshal(t, &items[i])
	got := f.expect(t, false, func(ctx context.Context) (any, error) { return f.s.handleCompletionResolve(ctx, item) })
	resolved, ok := got.(*protocol.CompletionItem)
	if !ok {
		t.Fatalf("resolve = %T, want *protocol.CompletionItem", got)
	}
	if doc := fmt.Sprintf("%+v", resolved.Documentation); !strings.Contains(doc, "New returns a") {
		t.Errorf("documentation = %s, want the declaration's", doc)
	}
}

func TestHandleDefinition_ColdBuild(t *testing.T) {
	tests := []struct {
		name, before, text string
		waits, inDep       bool
		line               uint32
	}{
		{name: "local", before: "use(", text: "local)", line: 9},
		{name: "symbol of an import", before: "dep.", text: "New", waits: true, inDep: true, line: 7},
		{name: "field through an import", before: "use(v.", text: "N)", waits: true, inDep: true, line: 4},
	}
	// A cold build has the imports' declarations, with their positions.
	for _, state := range coldStates {
		for _, tt := range tests {
			t.Run(state.name+"/"+tt.name, func(t *testing.T) {
				f := state.fixture(t)
				params := mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: f.at(t, tt.before, tt.text)})
				got := f.expect(t, tt.waits && !f.building, func(ctx context.Context) (any, error) {
					return f.s.handleDefinition(ctx, params)
				})
				f.wantLocation(t, got, tt.inDep, tt.line)
			})
		}
	}
}

func TestHandleTypeDefinition_ColdBuild(t *testing.T) {
	tests := []struct {
		name, before, text string
		waits              bool
	}{
		{name: "type of an import", before: "use(", text: "v.N)", waits: true},
		{name: "qualified type", before: "dep.", text: "New", waits: true},
	}
	for _, state := range coldStates {
		for _, tt := range tests {
			t.Run(state.name+"/"+tt.name, func(t *testing.T) {
				f := state.fixture(t)
				params := mustMarshal(t, &protocol.TypeDefinitionParams{TextDocumentPositionParams: f.at(t, tt.before, tt.text)})
				got := f.expect(t, tt.waits, func(ctx context.Context) (any, error) {
					return f.s.handleTypeDefinition(ctx, params)
				})
				if tt.name == "type of an import" {
					f.wantLocation(t, got, true, 4)
				}
			})
		}
	}
}

// wantLocation fails t unless result is one location, at line of dep.go or
// main.go.
func (f coldFixture) wantLocation(t *testing.T, result any, inDep bool, line uint32) {
	t.Helper()
	locs, ok := result.(protocol.LocationSlice)
	if !ok || len(locs) != 1 {
		t.Fatalf("locations = %+v, want one", result)
	}
	file := f.main
	if inDep {
		file = f.dep
	}
	if got := locs[0].URI.FsPath(); !sameFile(t, got, file) || locs[0].Range.Start.Line != line {
		t.Errorf("location = %s:%d, want %s:%d", got, locs[0].Range.Start.Line, file, line)
	}
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		t.Fatalf("resolve %s, %s: %v, %v", a, b, errA, errB)
	}
	return ra == rb
}
