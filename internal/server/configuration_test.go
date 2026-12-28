package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// sessionClient drives a Server through a real Serve loop the way an editor
// does: it answers the server's own requests and records them.
type sessionClient struct {
	t *testing.T
	s *Server

	in *io.PipeWriter

	mu            sync.Mutex
	nextID        int
	pending       map[string]chan json.RawMessage
	section       string // the "gopls" section; "" answers null
	registrations []string
	diagnostics   map[string][]string   // uri to the last published messages
	publishedLog  map[string][][]string // uri to every publication
	edits         []string              // workspace/applyEdit params
	createReply   string                // to window/workDoneProgress/create: "" accepts, "error", or "none"
	told          []string              // what work was reported, see tell
	tokens        []string              // of those, the progress tokens
}

func newSessionClient(t *testing.T) *sessionClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	c := &sessionClient{t: t, in: inW, pending: map[string]chan json.RawMessage{}}
	c.s = New(rpcServer, Options{Logger: newTestLogger(t)})
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = rpcServer.Serve(context.Background(), inR, outW)
	}()
	read := make(chan struct{})
	go func() {
		defer close(read)
		c.read(bufio.NewReader(outR))
	}()
	// Registered after the caller's temp dirs, so it runs before they are
	// removed: Serve drains every background load first.
	t.Cleanup(func() {
		_ = inW.Close()
		<-served
		_ = outW.Close()
		<-read
		c.s.Stop() // releases the sessions of other modules
		if ws := c.s.workspace(); ws != nil {
			ws.engine.Stop()
			ws.engine.Wait()
			ws.rootFallback.Stop()
			ws.rootFallback.Wait()
		}
		if idx := c.s.idx.Load(); idx != nil {
			_ = idx.db.Close()
		}
	})
	return c
}

func (c *sessionClient) read(r *bufio.Reader) {
	for {
		length := 0
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
				length, _ = strconv.Atoi(v)
			}
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &m) != nil {
			continue
		}
		if m.ID == nil {
			c.notified(m.Method, m.Params)
			continue
		}
		if m.Method == "" {
			c.mu.Lock()
			ch := c.pending[string(m.ID)]
			delete(c.pending, string(m.ID))
			c.mu.Unlock()
			if ch != nil {
				result := m.Result
				if m.Error != nil {
					result = m.Error
				}
				ch <- result
			}
			continue
		}
		c.answer(m.ID, m.Method, m.Params)
	}
}

// answer replies to a server request. It writes from its own goroutine so
// that reading never waits on the server's read loop.
func (c *sessionClient) answer(id json.RawMessage, method string, params json.RawMessage) {
	c.mu.Lock()
	result := "null"
	switch method {
	case protocol.MethodWorkspaceConfiguration:
		result = "[null]"
		if c.section != "" {
			result = "[" + c.section + "]"
		}
	case protocol.MethodClientRegisterCapability:
		c.registrations = append(c.registrations, string(params))
	case protocol.MethodWorkspaceApplyEdit:
		c.edits = append(c.edits, string(params))
		result = `{"applied":true}`
	case protocol.MethodWindowWorkDoneProgressCreate:
		c.tellLocked(method, params)
		switch c.createReply {
		case "error":
			c.mu.Unlock()
			go c.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"no progress"}}`, id))
			return
		case "none":
			c.mu.Unlock()
			return
		}
	}
	c.mu.Unlock()
	go c.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result))
}

func (c *sessionClient) write(body string) {
	_, _ = fmt.Fprintf(c.in, "Content-Length: %d\r\n\r\n%s", len(body), body)
}

func (c *sessionClient) setSection(section string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.section = section
}

func (c *sessionClient) notify(method, params string) {
	c.write(fmt.Sprintf(`{"jsonrpc":"2.0","method":%q,"params":%s}`, method, params))
}

func (c *sessionClient) call(method, params string) json.RawMessage {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := strconv.Itoa(c.nextID)
	ch := make(chan json.RawMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	c.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":%q,"params":%s}`, id, method, params))
	select {
	case result := <-ch:
		return result
	case <-time.After(30 * time.Second):
		c.t.Fatalf("%s: no response", method)
		return nil
	}
}

// start performs the handshake for root with the given client capabilities
// and initializationOptions.
func (c *sessionClient) start(root, capabilities, initOptions string) {
	c.t.Helper()
	rootURI, err := json.Marshal(string(uri.File(root)))
	if err != nil {
		c.t.Fatalf("marshal root uri: %v", err)
	}
	c.call(protocol.MethodInitialize, fmt.Sprintf(`{"capabilities":%s,"initializationOptions":%s,"workspaceFolders":[{"uri":%s,"name":"ws"}]}`,
		capabilities, initOptions, rootURI))
	c.notify(protocol.MethodInitialized, `{}`)
}

// referenceFiles returns the base names of the files referencing the symbol
// at pos in path.
func (c *sessionClient) referenceFiles(path string, line, character int) []string {
	c.t.Helper()
	raw := c.call(protocol.MethodTextDocumentReferences, fmt.Sprintf(
		`{"textDocument":{"uri":%q},"position":{"line":%d,"character":%d},"context":{"includeDeclaration":false}}`,
		uri.File(path), line, character))
	var locs []protocol.Location
	if protocol.Unmarshal(raw, &locs) != nil {
		return nil // an error object while the index is being swapped
	}
	files := make([]string, len(locs))
	for i, l := range locs {
		files[i] = filepath.Base(l.URI.FsPath())
	}
	return files
}

// eventually polls cond until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// writeModule writes files (slash-separated relative path to content) into a
// new temp directory and returns it.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
	}
	return root
}

var taggedModule = map[string]string{
	"go.mod":            "module example.com/tagged\n\ngo 1.26\n",
	"lib/lib.go":        "package lib\n\n// Always exists.\nfunc Always() {}\n",
	"lib/tagged.go":     "//go:build e2e\n\npackage lib\n\n// E2EOnly needs the e2e tag.\nfunc E2EOnly() int { return 1 }\n",
	"app/app.go":        "package app\n",
	"app/app_tagged.go": "//go:build e2e\n\npackage app\n\nimport \"example.com/tagged/lib\"\n\n// Use calls E2EOnly.\nfunc Use() int { lib.Always(); return lib.E2EOnly() }\n",
}

// prebuildIndex builds root's facts index for buildFlags where the server
// will look for it, so that no test launches the indexer subprocess (which
// would be this test binary).
func prebuildIndex(t *testing.T, root string, buildFlags ...string) {
	t.Helper()
	opts := graph.Options{Dir: root, BuildFlags: buildFlags}
	snap, err := graph.Load(opts, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	dbPath := configDBFile(root, opts.ConfigKey())
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)
}

// recordGraphLoads records the BuildFlags of every initial graph load.
func recordGraphLoads(t *testing.T) func() [][]string {
	t.Helper()
	var mu sync.Mutex
	var loads [][]string
	orig := graphLoad
	t.Cleanup(func() { graphLoad = orig })
	graphLoad = func(ctx context.Context, opts graph.Options, patterns ...string) (*graph.Snapshot, error) {
		mu.Lock()
		loads = append(loads, opts.BuildFlags)
		mu.Unlock()
		return orig(ctx, opts, patterns...)
	}
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(loads)
	}
}

// TestSession_BuildFlagsResolveTaggedFile checks that a file behind a build
// constraint is part of the workspace, and of cross-package queries, when
// buildFlags carries its tag, in each place a client can put the setting.
func TestSession_BuildFlagsResolveTaggedFile(t *testing.T) {
	const settings = `{"buildFlags":["-tags=e2e"],"hints":{"parameterNames":false}}`
	tests := []struct {
		name         string
		capabilities string
		initOptions  string
		section      string
		push         string
	}{
		{name: "initializationOptions flat", capabilities: `{}`, initOptions: settings},
		{name: "initializationOptions nested", capabilities: `{}`, initOptions: `{"gopls":` + settings + `}`},
		{name: "workspace/configuration", capabilities: `{"workspace":{"configuration":true}}`, initOptions: `null`, section: settings},
		{name: "didChangeConfiguration", capabilities: `{}`, initOptions: `null`, push: `{"settings":{"gopls":` + settings + `}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root := writeModule(t, taggedModule)
			prebuildIndex(t, root)
			prebuildIndex(t, root, "-tags=e2e")
			loads := recordGraphLoads(t)

			c := newSessionClient(t)
			c.setSection(tt.section)
			c.start(root, tt.capabilities, tt.initOptions)
			if tt.push != "" {
				c.notify(protocol.MethodWorkspaceDidChangeConfiguration, tt.push)
			}

			declared := filepath.Join(root, "lib", "tagged.go")
			eventually(t, "a reference from app_tagged.go", func() bool {
				return slices.Contains(c.referenceFiles(declared, 5, 5), "app_tagged.go")
			})
			if c.s.hintsEnabled()["parameterNames"] {
				t.Error("parameterNames hints enabled, want disabled by the same settings")
			}
			// Settings known before the load must not cost a second one.
			if got := loads(); tt.push == "" && (len(got) != 1 || !slices.Equal(got[0], []string{"-tags=e2e"})) {
				t.Errorf("initial graph loads ran with %q, want one with -tags=e2e", got)
			}
		})
	}
}

// TestSession_ConfigurationChangeSwitchesWorkspace checks that changing
// buildFlags at runtime reloads the workspace and serves only the new
// configuration's facts, in both directions, and that an empty notification
// makes golance ask the client.
func TestSession_ConfigurationChangeSwitchesWorkspace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, taggedModule)
	prebuildIndex(t, root)
	prebuildIndex(t, root, "-tags=e2e")

	c := newSessionClient(t)
	c.setSection(`{"buildFlags":["-tags=e2e"]}`)
	c.start(root, `{"workspace":{"configuration":true}}`, `null`)
	// Both configurations build lib.go: a query in an excluded file is answered
	// from source, and so says nothing about which facts are served.
	declared := filepath.Join(root, "lib", "lib.go")
	tagged := func() bool { return slices.Contains(c.referenceFiles(declared, 3, 5), "app_tagged.go") }
	eventually(t, "the tagged workspace", tagged)

	c.setSection(`{}`)
	c.notify(protocol.MethodWorkspaceDidChangeConfiguration, `{"settings":null}`)
	eventually(t, "the untagged workspace", func() bool {
		ws := c.s.workspace()
		return ws.snap.ConfigKey() == "" && c.s.idx.Load() != nil
	})
	if tagged() {
		t.Error("references still report a file excluded by the new configuration")
	}

	c.setSection(`{"buildFlags":["-tags=e2e"]}`)
	c.notify(protocol.MethodWorkspaceDidChangeConfiguration, `{}`)
	eventually(t, "the tagged workspace again", tagged)
}

// TestSession_RegistersModuleFileWatchers checks that the client is asked to
// report module file changes, not only .go ones.
func TestSession_RegistersModuleFileWatchers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, taggedModule)
	prebuildIndex(t, root)

	c := newSessionClient(t)
	c.start(root, `{"workspace":{"didChangeWatchedFiles":{"dynamicRegistration":true},"didChangeConfiguration":{"dynamicRegistration":true}}}`, `null`)

	want := []string{`"**/*.go"`, `"**/go.mod"`, `"**/go.sum"`, `"**/go.work"`, `"**/go.work.sum"`, protocol.MethodWorkspaceDidChangeConfiguration}
	eventually(t, fmt.Sprintf("registrations of %v", want), func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		all := strings.Join(c.registrations, "\n")
		return !slices.ContainsFunc(want, func(w string) bool { return !strings.Contains(all, w) })
	})
}

// TestAwaitConfiguration_IsBounded checks that a client that never answers
// workspace/configuration only delays the initial load by configHoldTimeout.
func TestAwaitConfiguration_IsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(rpc.NewServer(), Options{Logger: newTestLogger(t)})
		s.config.pull.Store(true)
		start := time.Now()
		s.awaitConfiguration(context.Background())
		if got := time.Since(start); got != configHoldTimeout {
			t.Errorf("awaitConfiguration waited %s, want %s", got, configHoldTimeout)
		}
	})
}

// TestPullConfiguration_LateAnswerIsApplied checks that what a client answers
// to workspace/configuration holds however long it took.
func TestPullConfiguration_LateAnswerIsApplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
		s := New(rpcServer, Options{Logger: newTestLogger(t)})
		pr, pw := io.Pipe()
		served := make(chan struct{})
		go func() {
			defer close(served)
			_ = rpcServer.Serve(context.Background(), pr, io.Discard)
		}()
		defer func() {
			_ = pw.Close()
			<-served
		}()
		synctest.Wait()

		go s.pullConfiguration(context.Background(), s.nextTicket())
		time.Sleep(time.Hour)
		// The first request of a server has the id 1.
		const answer = `{"jsonrpc":"2.0","id":1,"result":[{"hints":{"parameterNames":false}}]}`
		if _, err := fmt.Fprintf(pw, "Content-Length: %d\r\n\r\n%s", len(answer), answer); err != nil {
			t.Fatalf("answer workspace/configuration: %v", err)
		}
		synctest.Wait()

		if s.hintsEnabled()[langfeat.ParameterNames] {
			t.Error("parameter name hints are enabled, want them off as the client answered")
		}
	})
}

// TestApplyClientSettings_DiscardsStalePull checks that a reply to an older
// request cannot overwrite settings that arrived after it was sent.
func TestApplyClientSettings_DiscardsStalePull(t *testing.T) {
	s := New(rpc.NewServer(), Options{Logger: newTestLogger(t)})
	pull := s.nextTicket()
	push := s.nextTicket()
	s.applyClientSettings(push, parseSettings(protocol.LSPAny(`{"hints":{"parameterNames":false}}`)).settings)
	s.applyClientSettings(pull, userSettings{})
	if s.hintsEnabled()["parameterNames"] {
		t.Error("parameterNames enabled, want the newer setting kept")
	}
}

// TestSettingsLayers_Precedence checks the merge between
// initializationOptions and the client's configuration.
func TestSettingsLayers_Precedence(t *testing.T) {
	s := New(rpc.NewServer(), Options{Logger: newTestLogger(t)})
	s.applyInitializationOptions(protocol.LSPAny(`{"gopls":{
		"buildFlags":["-tags=base"],"env":{"A":"base","B":"base"},
		"hints":{"parameterNames":false},"codelenses":{"test":true}}}`))

	push := func(params string) {
		t.Helper()
		if err := s.handleDidChangeConfiguration(context.Background(), json.RawMessage(params)); err != nil {
			t.Fatalf("handleDidChangeConfiguration: %v", err)
		}
	}
	check := func(flags []string, env map[string]string, parameterNames, testLens, generateLens bool) {
		t.Helper()
		load := s.configured(graph.Options{})
		if !slices.Equal(load.BuildFlags, flags) {
			t.Errorf("BuildFlags = %q, want %q", load.BuildFlags, flags)
		}
		if fmt.Sprint(load.Env) != fmt.Sprint(env) {
			t.Errorf("Env = %v, want %v", load.Env, env)
		}
		if got := s.hintsEnabled()["parameterNames"]; got != parameterNames {
			t.Errorf("parameterNames = %v, want %v", got, parameterNames)
		}
		if got := s.codeLensEnabled(codeLensTest); got != testLens {
			t.Errorf("test lens = %v, want %v", got, testLens)
		}
		if got := s.codeLensEnabled(codeLensGenerate); got != generateLens {
			t.Errorf("generate lens = %v, want %v", got, generateLens)
		}
	}
	check([]string{"-tags=base"}, map[string]string{"A": "base", "B": "base"}, false, true, true)

	push(`{"settings":{"gopls":{"buildFlags":["-tags=client"],"env":{"B":"client"},"codelenses":{"generate":false},"hints":{}}}}`)
	check([]string{"-tags=client"}, map[string]string{"A": "base", "B": "client"}, true, true, false)

	// An explicitly empty section drops the client layer.
	push(`{"settings":{"gopls":{}}}`)
	check([]string{"-tags=base"}, map[string]string{"A": "base", "B": "base"}, false, true, true)

	// Without workspace/configuration, a notification carrying nothing for
	// golance changes nothing.
	push(`{"settings":{"gopls":{"buildFlags":["-tags=client"]}}}`)
	for _, params := range []string{`{"settings":null}`, `{"settings":{}}`, `{"settings":{"other":{}}}`} {
		push(params)
		check([]string{"-tags=client"}, map[string]string{"A": "base", "B": "base"}, false, true, true)
	}
}

// TestLoadOptions_DefaultValuesAreNotAConfiguration checks that settings
// spelling out the defaults share the default configuration's caches.
func TestLoadOptions_DefaultValuesAreNotAConfiguration(t *testing.T) {
	p := parseSettings(protocol.LSPAny(`{"buildFlags":[],"env":{},"directoryFilters":["-**/node_modules"]}`))
	opts := p.settings.loadOptions()
	if key := opts.ConfigKey(); key != "" {
		t.Errorf("ConfigKey = %q, want the default configuration", key)
	}
}

// TestParseSettings checks both payload shapes and that bad values only drop
// their own setting.
func TestParseSettings(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		present  bool
		flags    []string
		filters  []string
		env      string
		hints    string
		problems int
		ignored  []string
	}{
		{name: "empty", raw: ``},
		{name: "null", raw: `null`},
		{name: "empty object", raw: `{}`},
		{name: "lua empty table", raw: `[]`},
		{name: "flat", raw: `{"buildFlags":["-tags=a"],"env":{"K":"v"},"hints":{"constantValues":true},"directoryFilters":["-x"]}`, present: true, flags: []string{"-tags=a"}, env: "map[K:v]", hints: "map[constantValues:true]", filters: []string{"-x"}},
		{name: "nested", raw: `{"gopls":{"buildFlags":["-tags=a"]}}`, present: true, flags: []string{"-tags=a"}},
		{name: "nested beside other servers", raw: `{"lua":{"x":1},"gopls":{"buildFlags":["-tags=a"]}}`, present: true, flags: []string{"-tags=a"}},
		{name: "nested empty", raw: `{"gopls":[]}`, present: true},
		{name: "hierarchical key", raw: `{"build.buildFlags":["-tags=a"]}`, present: true, flags: []string{"-tags=a"}},
		{name: "lua empty tables as values", raw: `{"buildFlags":{},"env":[],"hints":[]}`, present: true, flags: []string{}, env: "map[]", hints: "map[]"},
		{name: "unknown keys", raw: `{"gofumpt":true,"semanticTokens":true}`, ignored: []string{"gofumpt", "semanticTokens"}},
		{name: "not an object", raw: `"x"`, problems: 1},
		{name: "not JSON", raw: `{not`, problems: 1},
		{name: "section not an object", raw: `{"gopls":3}`, present: true, problems: 1},
		{name: "bad values", raw: `{"buildFlags":"-tags=a","env":{"K":1,"L":"ok"},"hints":{"a":"yes"},"directoryFilters":["x","-y"]}`, present: true, env: "map[L:ok]", hints: "map[]", filters: []string{"-y"}, problems: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := parseSettings(protocol.LSPAny(tt.raw))
			if p.present != tt.present {
				t.Errorf("present = %v, want %v", p.present, tt.present)
			}
			var flags, filters []string
			if p.settings.buildFlags != nil {
				flags = *p.settings.buildFlags
			}
			if p.settings.directoryFilters != nil {
				filters = *p.settings.directoryFilters
			}
			if !slices.Equal(flags, tt.flags) || (tt.flags == nil) != (p.settings.buildFlags == nil) {
				t.Errorf("buildFlags = %#v, want %#v", flags, tt.flags)
			}
			if !slices.Equal(filters, tt.filters) {
				t.Errorf("directoryFilters = %q, want %q", filters, tt.filters)
			}
			if got := mapString(p.settings.env); got != tt.env {
				t.Errorf("env = %q, want %q", got, tt.env)
			}
			if got := mapString(p.settings.hints); got != tt.hints {
				t.Errorf("hints = %q, want %q", got, tt.hints)
			}
			if len(p.problems) != tt.problems {
				t.Errorf("problems = %q, want %d", p.problems, tt.problems)
			}
			if !slices.Equal(p.ignored, tt.ignored) {
				t.Errorf("ignored = %q, want %q", p.ignored, tt.ignored)
			}
		})
	}
}

// mapString renders m, distinguishing an unset (nil) map as "".
func mapString[V any](m map[string]V) string {
	if m == nil {
		return ""
	}
	return fmt.Sprint(m)
}

// TestWorkspaceRoot checks which directory covers several workspace folders.
func TestWorkspaceRoot(t *testing.T) {
	root := writeModule(t, map[string]string{
		"mono/go.work":         "go 1.26\n\nuse (\n\t./a\n\t./b\n)\n",
		"mono/a/go.mod":        "module a\n\ngo 1.26\n",
		"mono/a/pkg/p.go":      "package p\n",
		"mono/b/go.mod":        "module b\n\ngo 1.26\n",
		"single/go.mod":        "module s\n\ngo 1.26\n",
		"single/sub/s.go":      "package sub\n",
		"single/nested/go.mod": "module n\n\ngo 1.26\n",
		"other/go.mod":         "module o\n\ngo 1.26\n",
	})
	dir := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	tests := []struct {
		name      string
		folders   []string
		want      string
		uncovered []string
	}{
		{name: "one folder", folders: []string{"mono/a"}, want: "mono/a"},
		{name: "ancestor listed second", folders: []string{"single/sub", "single"}, want: "single"},
		{name: "go.work covers all", folders: []string{"mono/a", "mono/b"}, want: "mono"},
		{name: "unrelated modules", folders: []string{"single", "other"}, want: "single", uncovered: []string{"other"}},
		{name: "nested module without go.work", folders: []string{"single", "single/nested"}, want: "single", uncovered: []string{"single/nested"}},
		{name: "plain parent directory is not a root", folders: []string{".", "single"}, want: ".", uncovered: []string{"single"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			folders := make([]string, len(tt.folders))
			for i, f := range tt.folders {
				folders[i] = dir(f)
			}
			got := workspaceRoot(folders)
			if got != dir(tt.want) {
				t.Errorf("workspaceRoot = %s, want %s", got, dir(tt.want))
			}
			var want []string
			for _, u := range tt.uncovered {
				want = append(want, dir(u))
			}
			if left := uncoveredFolders(got, folders); len(folders) > 1 && !slices.Equal(left, want) {
				t.Errorf("uncoveredFolders = %q, want %q", left, want)
			}
		})
	}
}

// TestIndexDBPerConfiguration checks that each configuration has its own
// index database, recognizable by its name, and that a new checkout is only
// seeded from a database of the same configuration.
func TestIndexDBPerConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	plain, tagged := configDBFile(root, ""), configDBFile(root, "abc")
	if plain != indexDBFile(root) || plain == tagged {
		t.Fatalf("configDBFile: default %s, tagged %s", plain, tagged)
	}
	for path, want := range map[string]string{plain: "", tagged: "abc", privateDBPath(tagged, "1-f"): "abc", privateDBPath(plain, "1-f"): ""} {
		if got := dbConfigKey(path); got != want {
			t.Errorf("dbConfigKey(%s) = %q, want %q", filepath.Base(path), got, want)
		}
	}
	for _, path := range []string{privateDBPath(plain, "1-f"), privateDBPath(tagged, "1-f")} {
		if ok, err := filepath.Match(privateIndexGlobPattern(root), path); err != nil || !ok {
			t.Errorf("private glob does not match %s (%v)", path, err)
		}
	}
}

// TestRunGoTests_UsesBuildFlagsAndEnv checks that the run-test code lens
// builds with the workspace's configuration, without which a tagged test is
// reported as having nothing to run.
func TestRunGoTests_UsesBuildFlagsAndEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// The fake HOME would otherwise move the build cache into the temp dir.
	t.Setenv("GOCACHE", t.TempDir())
	root := writeModule(t, map[string]string{
		"go.mod":      "module m\n\ngo 1.26\n",
		"p/p.go":      "package p\n",
		"p/p_test.go": "//go:build e2e\n\npackage p\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestTagged(t *testing.T) { t.Log(\"env=\" + os.Getenv(\"GOLANCE_PROBE\")) }\n",
	})
	snap, err := graph.Load(graph.Options{Dir: root, BuildFlags: []string{"-tags=e2e"}, Env: map[string]string{"GOLANCE_PROBE": "set"}}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := New(rpc.NewServer(), Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)

	var out bytes.Buffer
	if failed := s.runGoTests(context.Background(), filepath.Join(root, "p"), &out, []string{"TestTagged"}, nil); failed != 0 {
		t.Fatalf("runGoTests failed:\n%s", out.String())
	}
	for _, want := range []string{"--- PASS: TestTagged", "env=set"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestParseSettings_EditorFeatures(t *testing.T) {
	yes, no := true, false
	str := func(s string) *string { return &s }
	tests := []struct {
		name, raw string
		want      userSettings
		problems  int
	}{
		{name: "hover", raw: `{"gopls":{"hoverKind":"SingleLine","linkTarget":"","linksInHover":false}}`,
			want: userSettings{features: &featureSettings{hoverKind: str("SingleLine"), linkTarget: str(""), linksInHover: &no}}},
		{name: "links of gopls's own", raw: `{"ui.documentation.linksInHover":"gopls"}`, want: userSettings{features: &featureSettings{linksInHover: &yes}}},
		{name: "completion", raw: `{"usePlaceholders":true,"experimentalPostfixCompletions":false}`,
			want: userSettings{features: &featureSettings{usePlaceholders: &yes, postfix: &no}}},
		{name: "analyzers", raw: `{"staticcheck":true,"analyses":{"printf":false}}`,
			want: userSettings{features: &featureSettings{staticcheck: &yes, analyses: map[string]bool{"printf": false}}}},
		{name: "null is unset", raw: `{"hoverKind":null,"staticcheck":null}`},
		{name: "malformed", raw: `{"hoverKind":"Structured","usePlaceholders":"yes","linksInHover":1,"linkTarget":true}`, problems: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseSettings(protocol.LSPAny(tt.raw))
			if !reflect.DeepEqual(got.settings, tt.want) {
				t.Errorf("settings = %+v, want %+v", got.settings, tt.want)
			}
			if len(got.problems) != tt.problems || len(got.ignored) != 0 {
				t.Errorf("problems = %v, ignored = %v, want %d problems and nothing ignored", got.problems, got.ignored, tt.problems)
			}
		})
	}
}

// The later layer wins, setting by setting; "analyses" is merged by name.
func TestUserSettings_OverlayEditorFeatures(t *testing.T) {
	yes, no := true, false
	base := userSettings{features: &featureSettings{usePlaceholders: &yes, staticcheck: &yes, analyses: map[string]bool{"printf": false, "shadow": true}}}
	got := base.overlay(userSettings{features: &featureSettings{staticcheck: &no, analyses: map[string]bool{"shadow": false}}})
	want := userSettings{features: &featureSettings{usePlaceholders: &yes, staticcheck: &no, analyses: map[string]bool{"printf": false, "shadow": false}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("overlay = %+v, want %+v", got, want)
	}
}
