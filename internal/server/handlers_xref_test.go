package server

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
)

// TestResolverFor_UsesLogMessageNotShowMessage verifies that the
// one-time notice resolverFor sends while the index is still building
// goes out as window/logMessage, never window/showMessage: some clients
// (e.g. a terminal-based editor) render showMessage as a blocking modal the
// user must dismiss, which must not happen for a routine "still indexing"
// state — see logMessage's doc in indexer.go.
func TestResolverFor_UsesLogMessageNotShowMessage(t *testing.T) {
	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})

	if _, ok := s.resolverFor(t.Context(), needOpened); ok {
		t.Fatal("resolverFor() ok = true, want false: no index has been built yet")
	}

	written := out.String()
	if strings.Contains(written, protocol.MethodWindowShowMessage) {
		t.Errorf("resolverFor() sent %s; want only %s while the index is building (showMessage can block on a modal in some editors): %q",
			protocol.MethodWindowShowMessage, protocol.MethodWindowLogMessage, written)
	}
	if !strings.Contains(written, protocol.MethodWindowLogMessage) {
		t.Errorf("resolverFor() did not send %s: %q", protocol.MethodWindowLogMessage, written)
	}

	// A second call must not repeat the notice (see indexStatus.notice).
	out.Reset()
	if _, ok := s.resolverFor(t.Context(), needOpened); ok {
		t.Fatal("resolverFor() second call ok = true, want false")
	}
	if out.Len() != 0 {
		t.Errorf("resolverFor() second call sent %q, want nothing (one-time notice already sent)", out.String())
	}
}

// checkIndexUnavailableError asserts err is the distinct
// LSPErrorCodesRequestFailed error indexUnavailableError returns — never an
// ordinary nil (empty-result) error — so a caller (e.g. an automated
// client) can tell "the index is not available yet" apart from a genuine
// "0 matches" answer.
func checkIndexUnavailableError(t *testing.T, name string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: error = nil, want a distinct index-unavailable error", name)
	}
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("%s: error type = %T, want *rpc.Error", name, err)
	}
	if rpcErr.Code != int32(protocol.LSPErrorCodesRequestFailed) {
		t.Errorf("%s: error code = %d, want %d (LSPErrorCodesRequestFailed)", name, rpcErr.Code, protocol.LSPErrorCodesRequestFailed)
	}
}

// While there is no index, a request only it can answer fails instead of
// answering empty, which a client would read as "this symbol is unused".
func TestIndexUnavailable_ReturnsDistinctErrorNotEmptyResult(t *testing.T) {
	s, snap := newTestServerNoIndex(t)
	file := snap.Packages["example.com/servermod/greet"].GoFiles[0]
	doc := protocol.TextDocumentIdentifier{URI: uri.File(file)}
	decl := identPosition(t, file, 1) // Hello's declaration
	at := protocol.TextDocumentPositionParams{TextDocument: doc, Position: decl}
	span := func(p protocol.Position) protocol.Range {
		return protocol.Range{Start: p, End: protocol.Position{Line: p.Line, Character: p.Character + 1}}
	}
	greeting := span(identPositionIn(t, file, mustReadFile(t, file), "Greeting", 1))

	for name, request := range map[string]serverRequest{
		"references": requestOf(t, s.handleReferences, &protocol.ReferenceParams{TextDocumentPositionParams: at}),
		"implementation": requestOf(t, s.handleImplementation, &protocol.ImplementationParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: doc, Position: greeting.Start},
		}),
		"rename":        requestOf(t, s.handleRename, &protocol.RenameParams{TextDocumentPositionParams: at, NewName: "Greeting2"}),
		"prepareRename": requestOf(t, s.handlePrepareRename, &protocol.PrepareRenameParams{TextDocumentPositionParams: at}),
		"incomingCalls": requestOf(t, s.handleIncomingCalls, &protocol.CallHierarchyIncomingCallsParams{
			Item: protocol.CallHierarchyItem{Name: "Hello", URI: doc.URI, Range: span(decl)},
		}),
		"supertypes": requestOf(t, s.handleTypeHierarchySupertypes, &protocol.TypeHierarchySupertypesParams{
			Item: protocol.TypeHierarchyItem{Name: "Greeting", URI: doc.URI, Range: greeting},
		}),
		"subtypes": requestOf(t, s.handleTypeHierarchySubtypes, &protocol.TypeHierarchySubtypesParams{
			Item: protocol.TypeHierarchyItem{Name: "Greeting", URI: doc.URI, Range: greeting},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			result, err := request(t.Context())
			checkIndexUnavailableError(t, name, err)
			if result != nil {
				t.Errorf("result = %#v, want nil", result)
			}
		})
	}
}

// TestIndexUnavailableError_DistinguishesFailedFromBuilding pins
// indexUnavailableError's wording: it must say the index failed to build,
// not that it is "still building" (which would wrongly suggest a retry is
// already under way and will eventually succeed on its own), once
// warnIndexUnavailable has recorded a build attempt that left no index
// open at all (indexStatus.failBuild) — see its own doc.
func TestIndexUnavailableError_DistinguishesFailedFromBuilding(t *testing.T) {
	s, _ := newTestServerNoIndex(t)

	if err := s.indexUnavailableError(t.Context(), "references"); strings.Contains(err.Error(), "failed") {
		t.Errorf("indexUnavailableError() before any failure = %q, want it to describe an in-flight build, not a failure", err.Error())
	} else if !strings.Contains(err.Error(), "still building") {
		t.Errorf("indexUnavailableError() before any failure = %q, want it to mention the build is still in progress", err.Error())
	}

	s.status.failBuild()

	err := s.indexUnavailableError(t.Context(), "references")
	if !strings.Contains(err.Error(), "failed") {
		t.Errorf("indexUnavailableError() after a failed build = %q, want it to describe a failed build, not a routine still-building state", err.Error())
	}
	if strings.Contains(err.Error(), "still building") {
		t.Errorf("indexUnavailableError() after a failed build = %q, want it not to claim the index is still building", err.Error())
	}
}

// TestHandleRename_UnsavedFile checks that a rename reaches a file that only
// the editor has, which the facts index knows nothing about, and answers
// null, not an error, where there is nothing to rename.
func TestHandleRename_UnsavedFile(t *testing.T) {
	s, _, root := newTestServer(t)
	path := filepath.Join(root, "greet", "unsaved.go")
	const content = "package greet\n\nfunc Orphan() {}\n"
	openDoc(t, s, path, content)

	for _, tt := range []struct {
		name string
		pos  protocol.Position
		want string
	}{
		{"declaration", protocol.Position{Line: 2, Character: 5}, "package greet\n\nfunc Renamed() {}\n"},
		{"blank line", protocol.Position{Line: 1, Character: 0}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
					Position:     tt.pos,
				},
				NewName: "Renamed",
			}))
			if err != nil {
				t.Fatalf("handleRename error = %v, want nil", err)
			}
			if tt.want == "" {
				if result != nil {
					t.Fatalf("handleRename result = %#v, want nil", result)
				}
				return
			}
			edit, ok := result.(*protocol.WorkspaceEdit)
			if !ok {
				t.Fatalf("handleRename result type = %T, want *protocol.WorkspaceEdit", result)
			}
			if got := applyTextEdits(t, []byte(content), edit.Changes[uri.File(path)]); got != tt.want {
				t.Errorf("handleRename applied =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

// TestHandleRename_RenamesDirtyBuffer asserts that a rename is computed
// from a file's unsaved content: an edit there moved an occurrence off the
// column it has on disk.
func TestHandleRename_RenamesDirtyBuffer(t *testing.T) {
	s, _, root := newTestServer(t)
	path := filepath.Join(root, "greet", "greet.go")

	saved, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	openDoc(t, s, path, string(saved))

	const from = `g := Hello("world")`
	const to = `var x int; _ = x; g := Hello("world")`
	dirty := strings.Replace(string(saved), from, to, 1)
	if dirty == string(saved) {
		t.Fatalf("test fixture: %q not found in %s", from, path)
	}
	changeDoc(t, s, path, 2, dirty)

	result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Position:     identPosition(t, path, 1), // Hello's declaration
		},
		NewName: "Greet",
	}))
	if err != nil {
		t.Fatalf("handleRename(dirty buffer) error = %v, want nil", err)
	}
	edit, ok := result.(*protocol.WorkspaceEdit)
	if !ok {
		t.Fatalf("handleRename(dirty buffer) result type = %T, want *protocol.WorkspaceEdit", result)
	}
	got := applyTextEdits(t, []byte(dirty), edit.Changes[uri.File(path)])
	want := strings.NewReplacer("// Hello ", "// Greet ", "func Hello(", "func Greet(", `g := Hello(`, `g := Greet(`).Replace(dirty)
	if got != want {
		t.Errorf("handleRename(dirty buffer) applied to the buffer =\n%s\nwant\n%s", got, want)
	}
}

// positionAfter is where text starts after before in the file at path.
func positionAfter(t *testing.T, path, before, text string) protocol.Position {
	t.Helper()
	src := string(mustReadFile(t, path))
	i := strings.Index(src, before+text)
	if i < 0 {
		t.Fatalf("%s does not contain %q", path, before+text)
	}
	return positionIn(src, i+len(before))
}

// Definition and type definition answer with the index, and, for what needs
// none, while it is still missing and once none is coming.
func TestHandleDefinition_Targets(t *testing.T) {
	indexed, snap, _ := newTestServer(t)
	noIndex, _ := newTestServerNoIndex(t)
	givenUp, _ := newTestServerIndexGivenUp(t)

	for _, tt := range []struct {
		name string
		s    *Server
		// typeOf asks for the type definition.
		typeOf             bool
		pkg, before, ident string
		// wantFile ends the path of the answer.
		wantFile string
		// wantText, unless empty, is where in that file the answer starts.
		wantBefore, wantText string
	}{
		{
			name: "standard library", s: indexed, pkg: "depuse", before: "fmt.", ident: "Sprintf",
			wantFile: "fmt/print.go", wantBefore: "func ", wantText: "Sprintf(",
		},
		{
			name: "standard library, no index coming", s: givenUp, pkg: "depuse", before: "fmt.", ident: "Sprintf",
			wantFile: "fmt/print.go", wantBefore: "func ", wantText: "Sprintf(",
		},
		{
			name: "import path of the workspace", s: indexed, pkg: "depuse", before: `"example.com/servermod/`, ident: "greet",
			wantFile: "greet/greet.go", wantBefore: "package ", wantText: "greet",
		},
		{
			name: "import path of the standard library", s: indexed, pkg: "depuse", before: `"`, ident: `fmt"`,
			wantFile: "fmt/doc.go",
		},
		{
			name: "same package, no index yet", s: noIndex, pkg: "greet", before: "g := ", ident: "Hello",
			wantFile: "greet/greet.go", wantBefore: "func ", wantText: "Hello",
		},
		{
			name: "package qualifier", s: indexed, pkg: "depuse", before: "WriteString(", ident: "fmt",
			wantFile: "depuse/depuse.go", wantText: `"fmt"`,
		},
		{
			name: "package qualifier, no index yet", s: noIndex, pkg: "depuse", before: "WriteString(", ident: "fmt",
			wantFile: "depuse/depuse.go", wantText: `"fmt"`,
		},
		{
			name: "another workspace package", s: indexed, pkg: "depuse", before: "greet.", ident: "Greeting",
			wantFile: "greet/greet.go", wantBefore: "type ", wantText: "Greeting",
		},
		{
			name: "predeclared", s: indexed, pkg: "builtinuse", before: "return ", ident: "len",
			wantFile: "builtin/builtin.go", wantBefore: "func ", wantText: "len",
		},
		{
			name: "predeclared type", s: indexed, typeOf: true, pkg: "builtinuse", before: "Count(", ident: "v",
			wantFile: "builtin/builtin.go",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := snap.Packages["example.com/servermod/"+tt.pkg].GoFiles[0]
			at := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     positionAfter(t, file, tt.before, tt.ident),
			}
			request := requestOf(t, tt.s.handleDefinition, &protocol.DefinitionParams{TextDocumentPositionParams: at})
			if tt.typeOf {
				request = requestOf(t, tt.s.handleTypeDefinition, &protocol.TypeDefinitionParams{TextDocumentPositionParams: at})
			}
			result, err := request(t.Context())
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			locs, _ := result.(protocol.LocationSlice)
			if len(locs) != 1 {
				t.Fatalf("result = %#v, want a single location", result)
			}
			target := locs[0].URI.FsPath()
			if !strings.HasSuffix(filepath.ToSlash(target), tt.wantFile) {
				t.Fatalf("file = %q, want it to end with %q", target, tt.wantFile)
			}
			if tt.wantText == "" {
				if _, err := os.Stat(target); err != nil {
					t.Errorf("the file does not exist: %v", err)
				}
				return
			}
			if got, want := locs[0].Range.Start, positionAfter(t, target, tt.wantBefore, tt.wantText); got != want {
				t.Errorf("start = %+v, want %+v", got, want)
			}
		})
	}
}

// A cold build leaves the imports of the workspace's own packages unresolved,
// so what another of them declares is not known until the index is there.
func TestHandleDefinition_OtherWorkspacePackageWithoutIndex(t *testing.T) {
	s, snap := newTestServerNoIndex(t)
	file := snap.Packages["example.com/servermod/depuse"].GoFiles[0]
	at := protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
		Position:     positionAfter(t, file, "greet.", "Greeting"),
	}

	for name, request := range map[string]serverRequest{
		"definition":      requestOf(t, s.handleDefinition, &protocol.DefinitionParams{TextDocumentPositionParams: at}),
		"type definition": requestOf(t, s.handleTypeDefinition, &protocol.TypeDefinitionParams{TextDocumentPositionParams: at}),
	} {
		result, err := request(t.Context())
		if locs, _ := result.(protocol.LocationSlice); err != nil || len(locs) != 0 {
			t.Errorf("%s = %#v, %v, want no location", name, result, err)
		}
	}
}

// An import path that names no package has no definition, and is no error.
func TestHandleDefinition_ImportPath_Unresolved(t *testing.T) {
	const source = "package a\n\nimport _ \"example.com/def/missing\"\n"
	s, paths := newIndexedServerOver(t, map[string]string{"go.mod": "module example.com/def\n\ngo 1.26\n", "a/a.go": source})

	at := positionIn(source, strings.Index(source, "missing"))
	if locs := definitionAtFile(t, s, paths["a/a.go"], at); len(locs) != 0 {
		t.Errorf("definition of an unresolved import = %+v, want none", locs)
	}
}

// The references of a package qualifier are its uses in the file, with the
// import spec as the declaration. The index records nothing for them.
func TestHandleReferences_PackageName(t *testing.T) {
	indexed, snap, _ := newTestServer(t)
	noIndex, _ := newTestServerNoIndex(t)
	noIndex.status.enter(indexBuilding)
	file := snap.Packages["example.com/servermod/depuse"].GoFiles[0]
	src := string(mustReadFile(t, file))
	decl := positionIn(src, strings.Index(src, `"fmt"`))
	use := positionIn(src, strings.Index(src, "fmt.Sprintf"))

	for _, tt := range []struct {
		name        string
		s           *Server
		declaration bool
		want        []protocol.Position
	}{
		{"indexed", indexed, false, []protocol.Position{use}},
		{"index building, with the declaration", noIndex, true, []protocol.Position{decl, use}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			result, err := tt.s.handleReferences(ctx, mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     use,
				},
				Context: protocol.ReferenceContext{IncludeDeclaration: tt.declaration},
			}))
			if err != nil {
				t.Fatalf("handleReferences: %v", err)
			}
			locs, _ := result.(protocol.LocationSlice)
			sort.Slice(locs, func(i, j int) bool { return compareLocation(locs[i], locs[j]) })
			var got []protocol.Position
			for _, loc := range locs {
				got = append(got, loc.Range.Start)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("references start at %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestHandleImplementation_TypeParameter(t *testing.T) {
	const source = `package p

type Walker interface{ Walk() }
type Person struct{}
func (*Person) Walk() {}
type Car struct{}

func Move[Named Walker, Inline interface{ Walk() }, Termed interface{ ~string; Walk() }]() {
	var _ Named
	var _ Inline
	var _ Termed
}
`
	s, paths := newIndexedServerOver(t, map[string]string{
		goModName: "module example.com/m\n\ngo 1.26\n",
		"p.go":    source,
	})
	file := paths["p.go"]
	var want []protocol.Location
	for _, name := range []string{"Walker", "Person"} {
		start := strings.Index(source, "type "+name) + len("type ")
		want = append(want, protocol.Location{
			URI: uri.File(file),
			Range: protocol.Range{
				Start: positionIn(source, start),
				End:   positionIn(source, start+len(name)),
			},
		})
	}
	for _, tt := range []struct {
		name string
		want []protocol.Location
	}{
		{"Named", want},
		{"Inline", want},
		{"Termed", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start := strings.Index(source, "var _ "+tt.name) + len("var _ ")
			result, err := s.handleImplementation(t.Context(), mustMarshal(t, &protocol.ImplementationParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     positionIn(source, start),
				},
			}))
			if err != nil {
				t.Fatalf("handleImplementation: %v", err)
			}
			got := implementationResultLocations(t, result)
			if !slices.Equal(got, tt.want) {
				t.Errorf("implementations = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestXrefPosition_OverlayReadErrorIsLogged pins the L7 fix: xrefPosition
// used to report ok=false identically whether the overlay read genuinely
// failed (e.g. the file vanished from disk) or pos merely fell outside an
// up-to-date buffer's bounds (an ordinary, self-healing race -- see
// xrefPosition's own doc). Only the former is now logged.
func TestXrefPosition_OverlayReadErrorIsLogged(t *testing.T) {
	s, _, root := newTestServer(t)
	var logBuf bytes.Buffer
	s.logger = log.New(&logBuf, "", 0)

	missing := filepath.Join(root, "does-not-exist.go")
	if _, _, ok := s.xrefPosition(missing, protocol.Position{}); ok {
		t.Fatalf("xrefPosition(%s) ok=true, want false for a nonexistent file", missing)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, missing) {
		t.Errorf("log output = %q, want it to name %s", logged, missing)
	}
}

// TestBuiltinDefLocation_MissingFileIsLogged is a regression test for the
// first half of Finding L9's remainder: builtinDefLocation used to report
// ok=false with no trace at all when builtin.go's resolved path no longer
// exists on disk (a relocated or removed toolchain install) — silently
// breaking Hover/Definition/TypeDefinition for every predeclared identifier
// for the rest of the process (see loadBuiltinFileOnce's process-lifetime
// cache) with nothing to explain why.
func TestBuiltinDefLocation_MissingFileIsLogged(t *testing.T) {
	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)
	missing := filepath.Join(t.TempDir(), "does-not-exist", "builtin.go")

	loc, ok := builtinDefLocation(logger, &langfeat.BuiltinDefInfo{Filename: missing, Line: 1, Col: 1, EndCol: 2})
	if ok {
		t.Fatalf("builtinDefLocation(%s) ok=true, want false for a nonexistent file (got %+v)", missing, loc)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, missing) {
		t.Errorf("log output = %q, want it to name %s", logged, missing)
	}
}
