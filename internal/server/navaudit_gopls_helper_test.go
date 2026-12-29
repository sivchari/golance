package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// requireGopls skips t unless a gopls binary is on PATH, per the audit's
// mandate to skip (not fail) when the oracle is absent.
func requireGopls(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not found on PATH; skipping golance-vs-gopls parity check")
	}
}

// goplsCacheEnv returns the GOCACHE/GOPLSCACHE overrides every gopls
// invocation (CLI or LSP) needs in this sandboxed environment: gopls's
// default cache locations (GOCACHE, and its own analysis cache under
// os.UserCacheDir()) live outside the sandbox's writable set.
func goplsCacheEnv(cacheDir string) []string {
	return []string{
		"GOCACHE=" + filepath.Join(cacheDir, "gocache"),
		"GOPLSCACHE=" + filepath.Join(cacheDir, "goplscache"),
	}
}

// navLoc holds the zero-based UTF-16 range of an LSP location.
type navLoc struct {
	file            string
	line, col       int
	endLine, endCol int
}

func (l navLoc) String() string {
	if l.endLine == l.line {
		return fmt.Sprintf("%s:%d:%d-%d", filepath.Base(l.file), l.line+1, l.col+1, l.endCol+1)
	}
	return fmt.Sprintf("%s:%d:%d-%d:%d", filepath.Base(l.file), l.line+1, l.col+1, l.endLine+1, l.endCol+1)
}

func locFromLSP(loc protocol.Location) navLoc {
	return navLoc{
		file:    loc.URI.FsPath(),
		line:    int(loc.Range.Start.Line),
		col:     int(loc.Range.Start.Character),
		endLine: int(loc.Range.End.Line),
		endCol:  int(loc.Range.End.Character),
	}
}

func locsFromLSP(locs protocol.LocationSlice) []navLoc {
	out := make([]navLoc, 0, len(locs))
	for _, l := range locs {
		out = append(out, locFromLSP(l))
	}
	return out
}

func sortLocs(locs []navLoc) {
	sort.Slice(locs, func(i, j int) bool {
		a, b := locs[i], locs[j]
		if a.file != b.file {
			return a.file < b.file
		}
		if a.line != b.line {
			return a.line < b.line
		}
		return a.col < b.col
	})
}

// locsEqualSet reports whether a and b contain the same navLocs, order
// insensitive -- the audit's contract for multi-location answers
// (references, implementation, call hierarchy edges).
func locsEqualSet(a, b []navLoc) bool {
	if len(a) != len(b) {
		return false
	}
	sortLocs(a)
	sortLocs(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func locsString(locs []navLoc) string {
	parts := make([]string, len(locs))
	for i, l := range locs {
		parts[i] = l.String()
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// goplsLSP is a live `gopls serve` subprocess driven directly over LSP.
type goplsLSP struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	in     *bufio.Reader // reads stdout
	root   string

	mu  sync.Mutex // one message exchange at a time
	seq int        // last request id
}

// goplsMessage is a JSON-RPC message sent to or read from gopls.
type goplsMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// send writes one message; a nil params sends no parameters.
func (g *goplsLSP) send(id json.RawMessage, method string, params any) error {
	msg := goplsMessage{JSONRPC: "2.0", ID: id, Method: method}
	if params != nil {
		raw, err := protocol.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal %s params: %w", method, err)
		}
		msg.Params = raw
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", method, err)
	}
	if _, err := fmt.Fprintf(g.stdin, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		return fmt.Errorf("write %s: %w", method, err)
	}
	return nil
}

func (g *goplsLSP) notify(method string, params any) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.send(nil, method, params)
}

// call sends a request and decodes its result into result, which may be nil.
// Everything gopls sends before the response is skipped, and ctx is checked
// between messages only.
func (g *goplsLSP) call(ctx context.Context, method string, params, result any) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seq++
	id := strconv.Itoa(g.seq)
	if err := g.send(json.RawMessage(id), method, params); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		body, err := readContentLengthFrame(g.in)
		if err != nil {
			return fmt.Errorf("read response to %s: %w", method, err)
		}
		var msg goplsMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			return fmt.Errorf("decode response to %s: %w", method, err)
		}
		if msg.Method != "" || string(msg.ID) != id {
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("%s (code %d)", msg.Error.Message, msg.Error.Code)
		}
		switch result := result.(type) {
		case nil:
			return nil
		case *json.RawMessage:
			*result = msg.Result
			return nil
		default:
			return protocol.Unmarshal(msg.Result, result)
		}
	}
}

// newGoplsLSP launches `gopls serve` rooted at root and completes the
// initialize/initialized handshake, returning a session ready for
// requests. It takes no *testing.T: sharedGopls (this suite's only caller)
// builds the package's one shared session inside a sync.Once, outside any
// single test's lifetime, so failures are reported via the returned error
// instead of t.Fatalf.
func newGoplsLSP(cacheDir, root string) (*goplsLSP, error) {
	cmd := exec.Command("gopls", "serve")
	// Keep gopls analysis private and reuse Go build artifacts.
	cmd.Env = append(os.Environ(), "GOPLSCACHE="+filepath.Join(cacheDir, "goplscache"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("gopls serve StdinPipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("gopls serve StdoutPipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("gopls serve start: %w", err)
	}

	g := &goplsLSP{cmd: cmd, stdin: stdin, stdout: stdout, in: bufio.NewReader(stdout), root: root}
	if err := g.initialize(); err != nil {
		return nil, err
	}
	return g, nil
}

// close shuts the session down: shutdown/exit over LSP, then waits for the
// child to exit, killing it if it does not within 10s. Only that timeout
// case is reported as an error -- gopls exiting on our own exit notification
// races harmlessly against its stdio pipes being closed right after, which
// routinely surfaces as a broken-pipe Wait() error and is not a real failure.
func (g *goplsLSP) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = g.call(ctx, protocol.MethodShutdown, nil, nil)
	_ = g.notify(protocol.MethodExit, nil)
	// Both ends, so that gopls sees stdin end and is not left writing to stdout.
	_ = g.stdin.Close()
	_ = g.stdout.Close()
	done := make(chan error, 1)
	go func() { done <- g.cmd.Wait() }()
	select {
	case <-done:
		return nil
	case <-time.After(10 * time.Second):
		_ = g.cmd.Process.Kill()
		<-done
		return fmt.Errorf("gopls serve did not exit after shutdown; killed")
	}
}

// initialize declares this suite's client capabilities -- workspace
// folder rooted at g.root, plus the navigation features it drives that
// have their own capability shape (typeHierarchy, typeDefinition,
// callHierarchy, rename's prepareSupport) -- and completes the
// initialize/initialized handshake. Capabilities are otherwise left
// minimal and workspace/configuration support is not declared, so gopls
// has no reason to make a server-to-client request this suite's
// client (which only ever reads its own call's matching response, silently
// skipping anything else -- see call) could never answer. linkSupport and
// workspaceEdit.documentChanges are also left undeclared, so gopls answers
// definition/references/implementation as Location|Location[] (never
// LocationLink[]) and rename as a plain "changes" map (never
// "documentChanges") -- the shapes this suite's decoders below assume.
func (g *goplsLSP) initialize() error {
	params := &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{
				URI:  uri.File(g.root),
				Name: filepath.Base(g.root),
			}}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				TypeHierarchy:  &protocol.TypeHierarchyClientCapabilities{},
				TypeDefinition: &protocol.TypeDefinitionClientCapabilities{},
				CallHierarchy:  &protocol.CallHierarchyClientCapabilities{},
				Rename:         &protocol.RenameClientCapabilities{},
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var result protocol.InitializeResult
	if err := g.call(ctx, protocol.MethodInitialize, params, &result); err != nil {
		return fmt.Errorf("gopls initialize: %w", err)
	}
	if err := g.notify(protocol.MethodInitialized, &protocol.InitializedParams{}); err != nil {
		return fmt.Errorf("gopls initialized: %w", err)
	}
	return nil
}

// didOpen sends textDocument/didOpen for file, so gopls has the same view of
// it an editor opening the file would -- needed since some gopls analyses
// are keyed off open documents rather than the on-disk workspace scan alone.
func (g *goplsLSP) didOpen(file string) error {
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return fmt.Errorf("read %s: %w", file, err)
	}
	if err := g.notify(protocol.MethodTextDocumentDidOpen, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        uri.File(file),
			LanguageID: "go",
			Version:    1,
			Text:       string(data),
		},
	}); err != nil {
		return fmt.Errorf("gopls didOpen %s: %w", file, err)
	}
	return nil
}

// --- the package's single shared gopls serve session ---

var (
	sharedGoplsOnce     sync.Once
	sharedGoplsInst     *goplsLSP
	errSharedGopls      error
	sharedGoplsCacheDir string
)

// navauditFilePaths lists every .go file (including _test.go) under
// testdata/module/navaudit, for sharedGopls's startup didOpen calls.
func navauditFilePaths(root string) ([]string, error) {
	base := filepath.Join(root, "navaudit")
	var out []string
	err := filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".go") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", base, err)
	}
	sort.Strings(out)
	return out, nil
}

// sharedGopls returns the package's single long-lived `gopls serve`
// session, started lazily on the first TestNavAudit_* call that needs one
// and shared by every case in every one of this file's tests, instead of
// either a fresh `gopls <subcommand>` process per case (~100 cold starts
// across Definition/References/PrepareRename/Implementation/CallHierarchy/
// Rename, each paying gopls's full workspace load -- this suite's
// dominant cost, dwarfing any one request) or the two independent
// sessions TestNavAudit_TypeDefinition and TestNavAudit_TypeHierarchy used
// to start on their own. TestMain closes it once, after every test in this
// binary has run (see closeSharedGopls).
func sharedGopls(t *testing.T, root string) *goplsLSP {
	t.Helper()
	sharedGoplsOnce.Do(func() {
		sharedGoplsInst, sharedGoplsCacheDir, errSharedGopls = startSharedGopls(root)
	})
	if errSharedGopls != nil {
		t.Fatalf("start shared gopls session: %v", errSharedGopls)
	}
	return sharedGoplsInst
}

// startSharedGopls does sharedGopls's actual work: create its cache
// directory, launch and initialize the session, and open every navaudit
// file. Kept t-free (unlike every other helper in this file) so it never
// has a *testing.T for os.MkdirTemp to shadow: sharedGoplsOnce.Do runs this
// exactly once, on whichever test happens to be first, so its cache
// directory must outlive that one test's own t.TempDir() -- through every
// other test in this binary, until TestMain's closeSharedGopls removes it.
func startSharedGopls(root string) (g *goplsLSP, cacheDir string, err error) {
	cacheDir, err = os.MkdirTemp("", "golance-navaudit-gopls-")
	if err != nil {
		return nil, "", fmt.Errorf("create shared gopls cache dir: %w", err)
	}
	g, err = newGoplsLSP(cacheDir, root)
	if err != nil {
		return nil, cacheDir, err
	}
	files, err := navauditFilePaths(root)
	if err != nil {
		return nil, cacheDir, err
	}
	for _, f := range files {
		if err := g.didOpen(f); err != nil {
			return nil, cacheDir, err
		}
	}
	return g, cacheDir, nil
}

// closeSharedGopls shuts the shared session down, if one was ever started,
// and removes its cache directory. Called once from TestMain, after every
// test in this binary has run.
func closeSharedGopls() {
	if sharedGoplsInst != nil {
		if err := sharedGoplsInst.close(); err != nil {
			fmt.Fprintf(os.Stderr, "navaudit: close shared gopls session: %v\n", err)
		}
	}
	if sharedGoplsCacheDir != "" {
		_ = os.RemoveAll(sharedGoplsCacheDir)
	}
}

func TestMain(m *testing.M) {
	if path := os.Getenv(holdDBEnv); path != "" {
		os.Exit(holdDB(path))
	}
	removeHome, err := isolateHome()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate HOME: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	closeSharedGopls()
	removeSharedDepCAS()
	removeHome()
	os.Exit(code)
}

// --- typed request/response helpers, one per navigation feature this
// suite compares against golance. ---

// decodeLocationResult decodes a raw textDocument/definition,
// textDocument/references, textDocument/implementation, or
// textDocument/typeDefinition JSON result shaped as null, a single
// Location, or a Location array (gopls never returns LocationLink here
// since linkSupport was not declared in initialize).
func decodeLocationResult(t *testing.T, raw json.RawMessage) []navLoc {
	t.Helper()
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var multi []protocol.Location
		if err := json.Unmarshal(raw, &multi); err != nil {
			t.Fatalf("decoding Location[] result: %v (%s)", err, trimmed)
		}
		return locsFromLSP(multi)
	}
	var single protocol.Location
	if err := json.Unmarshal(raw, &single); err != nil {
		t.Fatalf("decoding Location result: %v (%s)", err, trimmed)
	}
	return []navLoc{locFromLSP(single)}
}

// locationRequest issues method (one of
// textDocument/definition|references|implementation, each answering
// Location | Location[] | null since this suite never declares
// linkSupport) at (file, pos) against g and decodes the result via
// decodeLocationResult.
func (g *goplsLSP) locationRequest(t *testing.T, method string, params any) []navLoc {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var raw json.RawMessage
	if err := g.call(ctx, method, params, &raw); err != nil {
		t.Fatalf("gopls %s: %v", method, err)
	}
	return decodeLocationResult(t, raw)
}

// definition calls textDocument/definition.
func (g *goplsLSP) definition(t *testing.T, file string, pos protocol.Position) []navLoc {
	t.Helper()
	return g.locationRequest(t, protocol.MethodTextDocumentDefinition, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	})
}

// references calls textDocument/references with includeDeclaration:false,
// matching this suite's own golance-side calls.
func (g *goplsLSP) references(t *testing.T, file string, pos protocol.Position) []navLoc {
	t.Helper()
	return g.locationRequest(t, protocol.MethodTextDocumentReferences, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: false},
	})
}

// implementation calls textDocument/implementation.
func (g *goplsLSP) implementation(t *testing.T, file string, pos protocol.Position) []navLoc {
	t.Helper()
	return g.locationRequest(t, protocol.MethodTextDocumentImplementation, &protocol.ImplementationParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	})
}

// typeDefinitionOrErr calls textDocument/typeDefinition and returns gopls's
// own protocol error, if any, instead of failing the test: unlike golance's
// handleTypeDefinition (which always answers an empty result, never an LSP
// error, for "no named type here"), gopls answers a genuine JSON-RPC error
// for some positions (e.g. a zero- or multi-result function/method
// identifier -- see ./audit-navigation.md's typeDefinition findings), which
// callers that expect that need to tell apart from a routine empty result.
func (g *goplsLSP) typeDefinitionOrErr(t *testing.T, file string, pos protocol.Position) ([]navLoc, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Decoded as raw JSON, not protocol.TypeDefinitionResult, since that
	// union type's generated decoder cannot represent a JSON null result
	// (the routine "no type at this position" answer) at all -- it errors
	// with "cannot derive concrete type for nil interface with finite type
	// set" instead of leaving the interface nil.
	var raw json.RawMessage
	if err := g.call(ctx, protocol.MethodTextDocumentTypeDefinition, &protocol.TypeDefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	}, &raw); err != nil {
		return nil, err
	}
	return decodeLocationResult(t, raw), nil
}

// prepareRename calls textDocument/prepareRename and reports whether gopls
// considers the position renameable, returning its Range when it does.
// Decoded from raw JSON via an explicit key probe rather than
// protocol.PrepareRenameResult, for the same reason as typeDefinitionOrErr:
// a plain json.Unmarshal never wires in protocol's generated union decoder,
// and this needs to tell a genuine null (not renameable) apart from a decode
// error.
func (g *goplsLSP) prepareRename(t *testing.T, file string, pos protocol.Position) (*navLoc, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var raw json.RawMessage
	if err := g.call(ctx, protocol.MethodTextDocumentPrepareRename, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	}, &raw); err != nil {
		return nil, false
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("decoding PrepareRename result: %v (%s)", err, trimmed)
	}
	if _, ok := keys["placeholder"]; ok {
		var p protocol.PrepareRenamePlaceholder
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("decoding PrepareRenamePlaceholder result: %v (%s)", err, trimmed)
		}
		loc := rangeToNavLoc(file, p.Range)
		return &loc, true
	}
	if _, ok := keys["start"]; ok {
		var rng protocol.Range
		if err := json.Unmarshal(raw, &rng); err != nil {
			t.Fatalf("decoding Range result: %v (%s)", err, trimmed)
		}
		loc := rangeToNavLoc(file, rng)
		return &loc, true
	}
	t.Fatalf("gopls prepareRename: unrecognized result shape: %s", trimmed)
	return nil, false
}

// wireTextDocumentEdit mirrors one element of a WorkspaceEdit's
// "documentChanges" array in the shape gopls actually sends for a rename:
// a plain TextDocumentEdit (never the CreateFile/RenameFile/DeleteFile
// alternatives DocumentChange's other members represent -- a rename never
// needs those), whose own "edits" are plain TextEdits (never
// AnnotatedTextEdit or SnippetTextEdit, both gated behind client
// capabilities this suite's initialize never declares). Decoded through
// this concrete struct, not protocol.TextDocumentEdit itself, because its
// Edits field is typed as the union TextDocumentEditElement, and
// a plain json.Unmarshal never wires in protocol's generated union decoder
// (see prepareRename's doc for the same issue).
type wireTextDocumentEdit struct {
	TextDocument struct {
		URI uri.URI `json:"uri"`
	} `json:"textDocument"`
	Edits []protocol.TextEdit `json:"edits"`
}

// rename calls textDocument/rename and normalizes its result -- gopls
// answers with "documentChanges" (a TextDocumentEdit per file, itself
// gated on nothing this suite's initialize would need to opt into: the LSP
// spec makes it a server's own choice whenever it needs per-document
// versioning, not conditional on client capabilities) rather than the
// plain "changes" map protocol.WorkspaceEdit.Changes alone would decode --
// into a Changes-only *protocol.WorkspaceEdit, so every caller (starting
// with goplsRenameEditsLSP) can keep reading edit.Changes exactly like
// golanceRenameEdits already does for golance's own result.
func (g *goplsLSP) rename(t *testing.T, file string, pos protocol.Position, newName string) *protocol.WorkspaceEdit {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var raw json.RawMessage
	if err := g.call(ctx, protocol.MethodTextDocumentRename, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
		NewName: newName,
	}, &raw); err != nil {
		t.Fatalf("gopls textDocument/rename: %v", err)
	}
	var wire struct {
		Changes         map[uri.URI][]protocol.TextEdit `json:"changes"`
		DocumentChanges []wireTextDocumentEdit          `json:"documentChanges"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decoding WorkspaceEdit result: %v (%s)", err, raw)
	}
	edit := &protocol.WorkspaceEdit{Changes: map[uri.URI][]protocol.TextEdit{}}
	for u, edits := range wire.Changes {
		edit.Changes[u] = append(edit.Changes[u], edits...)
	}
	for _, dc := range wire.DocumentChanges {
		edit.Changes[dc.TextDocument.URI] = append(edit.Changes[dc.TextDocument.URI], dc.Edits...)
	}
	return edit
}

// prepareCallHierarchy calls textDocument/prepareCallHierarchy.
func (g *goplsLSP) prepareCallHierarchy(t *testing.T, file string, pos protocol.Position) []protocol.CallHierarchyItem {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var items []protocol.CallHierarchyItem
	if err := g.call(ctx, protocol.MethodTextDocumentPrepareCallHierarchy, &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	}, &items); err != nil {
		t.Fatalf("gopls textDocument/prepareCallHierarchy: %v", err)
	}
	return items
}

// incomingCalls and outgoingCalls take item by pointer, not value: like
// relatedTypeHierarchy in production code and this file's own
// supertypes/subtypes, this avoids copying the CallHierarchyItem
// (gocritic's hugeParam).
func (g *goplsLSP) incomingCalls(t *testing.T, item *protocol.CallHierarchyItem) []protocol.CallHierarchyIncomingCall {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var calls []protocol.CallHierarchyIncomingCall
	if err := g.call(ctx, protocol.MethodCallHierarchyIncomingCalls, &protocol.CallHierarchyIncomingCallsParams{Item: *item}, &calls); err != nil {
		t.Fatalf("gopls callHierarchy/incomingCalls: %v", err)
	}
	return calls
}

func (g *goplsLSP) outgoingCalls(t *testing.T, item *protocol.CallHierarchyItem) []protocol.CallHierarchyOutgoingCall {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var calls []protocol.CallHierarchyOutgoingCall
	if err := g.call(ctx, protocol.MethodCallHierarchyOutgoingCalls, &protocol.CallHierarchyOutgoingCallsParams{Item: *item}, &calls); err != nil {
		t.Fatalf("gopls callHierarchy/outgoingCalls: %v", err)
	}
	return calls
}

// prepareTypeHierarchy calls textDocument/prepareTypeHierarchy.
func (g *goplsLSP) prepareTypeHierarchy(t *testing.T, file string, pos protocol.Position) []protocol.TypeHierarchyItem {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var items []protocol.TypeHierarchyItem
	if err := g.call(ctx, protocol.MethodTextDocumentPrepareTypeHierarchy, &protocol.TypeHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	}, &items); err != nil {
		t.Fatalf("gopls textDocument/prepareTypeHierarchy: %v", err)
	}
	return items
}

// supertypes and subtypes take item by pointer, not value: like
// relatedTypeHierarchy in production code, this avoids copying the
// 128-byte protocol.TypeHierarchyItem (gocritic's hugeParam).
func (g *goplsLSP) supertypes(t *testing.T, item *protocol.TypeHierarchyItem) []protocol.TypeHierarchyItem {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var items []protocol.TypeHierarchyItem
	if err := g.call(ctx, protocol.MethodTypeHierarchySupertypes, &protocol.TypeHierarchySupertypesParams{Item: *item}, &items); err != nil {
		t.Fatalf("gopls typeHierarchy/supertypes: %v", err)
	}
	return items
}

func (g *goplsLSP) subtypes(t *testing.T, item *protocol.TypeHierarchyItem) []protocol.TypeHierarchyItem {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var items []protocol.TypeHierarchyItem
	if err := g.call(ctx, protocol.MethodTypeHierarchySubtypes, &protocol.TypeHierarchySubtypesParams{Item: *item}, &items); err != nil {
		t.Fatalf("gopls typeHierarchy/subtypes: %v", err)
	}
	return items
}

func typeHierarchyItemNames(items []protocol.TypeHierarchyItem) []string {
	names := make([]string, len(items))
	for i := range items {
		names[i] = items[i].Name
	}
	sort.Strings(names)
	return names
}
