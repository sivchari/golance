package server

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// coldAppFiles import lib in every way whose failure to resolve leads to
// errors that do not mention the import: an embedded type's promoted method
// and a dot import in a sibling file. app.go also holds a real type error and
// syntax.go a syntax error.
var coldAppFiles = map[string]string{
	"app.go":    "package app\n\nimport \"example.com/cold/lib\"\n\ntype wrapped struct{ lib.Cache }\n\nfunc use(w *wrapped) int { return w.Start() }\n\nvar _ int = \"real\"\n",
	"dot.go":    "package app\n\nimport . \"example.com/cold/lib\"\n\nvar _ = Helper()\n",
	"syntax.go": "package app\n\nfunc broken() {\n\tx := \n}\n",
}

const coldLib = "package lib\n\n// Cache is embedded by app.\ntype Cache interface{ Start() int }\n\n// Helper is dot imported by app.\nfunc Helper() int { return 1 }\n"

func coldFiles(dir string, files map[string]string) map[string]string {
	all := map[string]string{
		"go.mod":     "module example.com/cold\n\ngo 1.26\n",
		"lib/lib.go": coldLib,
	}
	for name, content := range files {
		all[dir+"/"+name] = content
	}
	return all
}

// publications decodes every textDocument/publishDiagnostics written so far:
// the messages of each publication of each file, in order.
func (b *lockedBuffer) publications(t *testing.T) map[string][][]string {
	t.Helper()
	got := make(map[string][][]string)
	for frame := range strings.SplitSeq(b.String(), "Content-Length:") {
		_, body, ok := strings.Cut(frame, "\r\n\r\n")
		if !ok {
			continue
		}
		var m struct {
			Method string `json:"method"`
			Params struct {
				URI         uri.URI `json:"uri"`
				Diagnostics []struct {
					Message string `json:"message"`
				} `json:"diagnostics"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(body), &m) != nil || m.Method != protocol.MethodTextDocumentPublishDiagnostics {
			continue
		}
		messages := make([]string, len(m.Params.Diagnostics))
		for i, d := range m.Params.Diagnostics {
			messages[i] = d.Message
		}
		path := m.Params.URI.FsPath()
		got[path] = append(got[path], messages)
	}
	return got
}

func lastPublication(all [][]string) []string {
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

func containsMessage(messages []string, substr string) bool {
	return slices.ContainsFunc(messages, func(m string) bool { return strings.Contains(m, substr) })
}

// assertNoConsequences fails if any publication ever held an error that only
// an unresolved import of lib explains.
func assertNoConsequences(t *testing.T, published map[string][][]string) {
	t.Helper()
	for path, all := range published {
		for _, messages := range all {
			for _, bad := range []string{"undefined", "has no field or method", "could not import"} {
				if containsMessage(messages, bad) {
					t.Errorf("%s was published with %q", filepath.Base(path), messages)
				}
			}
		}
	}
}

// onlySyntax reports whether every message ever published is a syntax error.
func onlySyntax(all [][]string) bool {
	for _, messages := range all {
		if slices.ContainsFunc(messages, func(m string) bool { return !strings.HasPrefix(m, "expected ") }) {
			return false
		}
	}
	return true
}

// newPublishingServer returns a Server over root, whose facts index is not
// open, and the notifications it writes.
func newPublishingServer(t *testing.T, root string) (*Server, *graph.Snapshot, *lockedBuffer) {
	t.Helper()
	return startPublishingServer(t, root, false)
}

// startPublishingServer drains the RPC connection before closing the index.
func startPublishingServer(t *testing.T, root string, indexed bool) (*Server, *graph.Snapshot, *lockedBuffer) {
	t.Helper()
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	var idx *indexState
	if indexed {
		idx, _ = newIndex(t, snap, root)
	}
	pr, pw := io.Pipe()
	out := &lockedBuffer{}
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	stopWorkspaceEngineOnCleanup(t, s)
	t.Cleanup(s.Stop)
	served := make(chan struct{})
	go func() {
		_ = rpcServer.Serve(context.Background(), pr, out)
		close(served)
	}()
	t.Cleanup(func() {
		_ = pw.Close()
		<-served
	})
	sendReadinessProbe(t, pw)

	s.setWorkspace(root, snap)
	if idx != nil {
		s.depExportCAS = idx.cas
		s.idx.Store(idx)
	}
	return s, snap, out
}

func openFromDisk(t *testing.T, s *Server, path string) {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	params := mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), LanguageID: "go", Version: 1, Text: string(text)},
	})
	if err := s.handleDidOpen(context.Background(), params); err != nil {
		t.Fatalf("handleDidOpen: %v", err)
	}
}

func buildColdIndex(t *testing.T, root string, snap *graph.Snapshot) string {
	t.Helper()
	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)
	return dbPath
}

// failIndexer makes every index build fail for the rest of the test.
func failIndexer(t *testing.T) {
	t.Helper()
	original := indexerCommand
	t.Cleanup(func() { indexerCommand = original })
	indexerCommand = func(ctx context.Context, _ string) *exec.Cmd { return exec.CommandContext(ctx, "false") }
}

// beginColdBuild puts s where buildIndex does once it has found no index to
// open.
func beginColdBuild(t *testing.T, s *Server) {
	t.Helper()
	awaitServerPersisting(t, s)
	s.status.enter(indexBuilding)
}

// publishedWithoutIndex checks what a check of app.go published before there
// is an index. In a cold build the imports come from their sources, so that is
// exactly its real type error, at app; with an existing index still being
// opened they cannot be had, so it is nothing. Either way dot.go has no error
// and syntax.go only syntax errors.
func publishedWithoutIndex(t *testing.T, out *lockedBuffer, building bool, app, dot, syntax string) {
	t.Helper()
	awaitLoaded(t, "the syntax error", func() bool {
		return containsMessage(lastPublication(out.publications(t)[syntax]), "expected ")
	})
	if building {
		awaitLoaded(t, "the real type error", func() bool {
			return containsMessage(lastPublication(out.publications(t)[app]), `"real"`)
		})
	}
	got := out.publications(t)
	for _, messages := range got[app] {
		if !building || len(messages) != 1 || !strings.Contains(messages[0], `"real"`) {
			t.Errorf("app.go was published without an index with %q", messages)
		}
	}
	if len(lastPublication(got[dot])) != 0 {
		t.Errorf("dot.go was published without an index with %q", got[dot])
	}
	if !onlySyntax(got[syntax]) {
		t.Errorf("syntax.go = %q, want syntax errors only", got[syntax])
	}
}

func TestColdIndex_PublishesNothingAMissingImportCanCause(t *testing.T) {
	tests := []struct {
		name     string
		building bool
		// prepare runs before the file is opened; the function it returns
		// ends the time without an index.
		prepare func(t *testing.T, s *Server, root string, snap *graph.Snapshot) func()
	}{
		{"first build", true, func(t *testing.T, s *Server, root string, snap *graph.Snapshot) func() {
			beginColdBuild(t, s)
			return func() {
				s.openIndexAfterBuild(context.Background(), buildColdIndex(t, root, snap), nil, "", 0)
			}
		}},
		{"another session's index", false, func(t *testing.T, s *Server, root string, snap *graph.Snapshot) func() {
			s.status.enter(indexRebuilding)
			return func() {
				s.openIndexAfterBuild(context.Background(), buildColdIndex(t, root, snap), nil, "", 0)
			}
		}},
		{"warm start", false, func(t *testing.T, s *Server, root string, snap *graph.Snapshot) func() {
			buildColdIndex(t, root, snap)
			return func() { s.buildIndex(context.Background(), root) }
		}},
		{"build fails for good", true, func(t *testing.T, s *Server, root string, _ *graph.Snapshot) func() {
			failIndexer(t)
			beginColdBuild(t, s)
			return func() { s.buildIndex(context.Background(), root) }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root := writeModule(t, coldFiles("app", coldAppFiles))
			s, snap, out := newPublishingServer(t, root)
			app := filepath.Join(root, "app", "app.go")
			dot := filepath.Join(root, "app", "dot.go")
			syntax := filepath.Join(root, "app", "syntax.go")
			openIndex := tt.prepare(t, s, root, snap)

			openFromDisk(t, s, app)
			publishedWithoutIndex(t, out, tt.building, app, dot, syntax)

			openIndex()

			awaitLoaded(t, "the real type error", func() bool {
				return containsMessage(lastPublication(out.publications(t)[app]), `"real"`)
			})
			done := out.publications(t)
			if got := lastPublication(done[app]); len(got) != 1 {
				t.Errorf("app.go = %q, want only the real type error", got)
			}
			if got := lastPublication(done[dot]); len(got) != 0 {
				t.Errorf("dot.go = %q, want none", got)
			}
			assertNoConsequences(t, done)
		})
	}
}

// Without an index nothing reindexes a saved file, so the packages importing
// it have to be checked again directly.
func TestColdIndex_AfterAFailedBuildASaveReachesImporters(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, coldFiles("app", coldAppFiles))
	s, _, out := newPublishingServer(t, root)
	failIndexer(t)
	app := filepath.Join(root, "app", "app.go")
	dot := filepath.Join(root, "app", "dot.go")
	lib := filepath.Join(root, "lib", "lib.go")

	openFromDisk(t, s, app)
	openFromDisk(t, s, lib)
	s.buildIndex(context.Background(), root)
	awaitLoaded(t, "the real type error", func() bool {
		return containsMessage(lastPublication(out.publications(t)[app]), `"real"`)
	})

	changed := strings.Replace(coldLib, "func Helper() int", "func Helper(n int) int", 1)
	if err := os.WriteFile(lib, []byte(changed), 0o600); err != nil {
		t.Fatalf("write %s: %v", lib, err)
	}
	params := mustMarshal(t, &protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(lib)},
		Text:         &changed,
	})
	if err := s.handleDidSave(context.Background(), params); err != nil {
		t.Fatalf("handleDidSave: %v", err)
	}

	awaitLoaded(t, "the importer to see the saved signature", func() bool {
		return containsMessage(lastPublication(out.publications(t)[dot]), "not enough arguments")
	})
}

// A module's session publishes, while its own index builds, no error a missing
// import causes, and the real one already.
func TestColdIndex_ModuleSessionWithholdsUntilItsBuildEnds(t *testing.T) {
	files := coldFiles("sub/app", coldAppFiles)
	files["main.go"] = "package main\n\nfunc main() {}\n"
	files["sub/go.mod"] = "module example.com/cold/sub\n\ngo 1.26\n\nrequire example.com/cold v0.0.0\n\nreplace example.com/cold => ../\n"
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, files)
	prebuildIndex(t, root)

	// The nested module's build hangs until release exists, then fails.
	release := filepath.Join(t.TempDir(), "release")
	original := indexerCommand
	t.Cleanup(func() { indexerCommand = original })
	indexerCommand = func(ctx context.Context, _ string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", `while [ ! -f "$0" ]; do sleep 0.05; done; exit 1`, release) //nolint:gosec // a fixed script; release is a test temp path
	}

	c := newSessionClient(t)
	c.startFolders(root)
	app := filepath.Join(root, "sub", "app", "app.go")
	syntax := filepath.Join(root, "sub", "app", "syntax.go")
	c.open(app)
	awaitLoaded(t, "the syntax error", func() bool {
		messages, _ := c.published(syntax)
		return containsMessage(messages, "expected ")
	})
	// The build is still hanging: this comes from the imports' sources.
	c.awaitDiagnostic(app, `"real"`)
	while := len(c.history(app))

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatalf("release the indexer: %v", err)
	}
	// The failed build has the open files checked again.
	awaitLoaded(t, "the check after the build", func() bool { return len(c.history(app)) > while })
	for _, messages := range c.history(app) {
		if len(messages) != 1 {
			t.Errorf("app.go was published with %q, want only the real type error", messages)
		}
	}
}

// A dependency named unlike the last element of its path leaves errors that
// name neither the import nor its path, such as "undefined: redis". The second
// package imports the same ones after they have already failed once.
func TestColdIndex_PublishesNothingForPackagesNamedUnlikeTheirPath(t *testing.T) {
	const uses = "\n\nimport (\n\t\"math/rand/v2\"\n\n\t\"example.com/go-redis/v9\"\n\t\"example.com/klog/v2\"\n)\n\nvar _ = rand.IntN(1)\n\nvar _ = redis.NewClient().Ping()\n\nvar _ = klog.Info\n"
	files := map[string]string{
		"go.mod":            "module example.com/cold\n\ngo 1.26\n\nrequire (\n\texample.com/go-redis/v9 v9.0.0\n\texample.com/klog/v2 v2.0.0\n)\n\nreplace (\n\texample.com/go-redis/v9 => ./redisdep\n\texample.com/klog/v2 => ./klogdep\n)\n",
		"app/app.go":        "package app" + uses + "\nvar _ int = \"real\"\n",
		"app/bad.go":        "package app\n\nfunc broken() {\n\tx := \n}\n",
		"two/two.go":        "package two" + uses,
		"two/bad.go":        "package two\n\nfunc broken() {\n\tx := \n}\n",
		"klogdep/go.mod":    "module example.com/klog/v2\n\ngo 1.26\n",
		"klogdep/klog.go":   "package klog\n\n// Info logs.\nfunc Info(...any) {}\n",
		"redisdep/go.mod":   "module example.com/go-redis/v9\n\ngo 1.26\n",
		"redisdep/redis.go": "package redis\n\n// Client is a client.\ntype Client struct{}\n\n// NewClient returns one.\nfunc NewClient() Client { return Client{} }\n\n// Ping pings.\nfunc (Client) Ping() error { return nil }\n",
	}
	for _, state := range coldStates {
		t.Run(state.name, func(t *testing.T) {
			building := state.name == "index being built"
			t.Setenv("HOME", t.TempDir())
			root := writeModule(t, files)
			s, snap, out := newPublishingServer(t, root)
			if building {
				beginColdBuild(t, s)
			} else {
				s.status.enter(indexRebuilding)
			}
			app := filepath.Join(root, "app", "app.go")
			two := filepath.Join(root, "two", "two.go")

			// A package's syntax error shows that it has been checked.
			for _, file := range []string{app, two} {
				bad := filepath.Join(filepath.Dir(file), "bad.go")
				openFromDisk(t, s, file)
				awaitLoaded(t, "the syntax error of "+filepath.Base(file), func() bool {
					return containsMessage(lastPublication(out.publications(t)[bad]), "expected ")
				})
			}
			if building {
				awaitLoaded(t, "the real type error", func() bool {
					return containsMessage(lastPublication(out.publications(t)[app]), `"real"`)
				})
			}
			cold := out.publications(t)
			for _, messages := range cold[app] {
				if !building || len(messages) != 1 || !strings.Contains(messages[0], `"real"`) {
					t.Errorf("app.go was published without an index with %q", messages)
				}
			}
			if len(lastPublication(cold[two])) != 0 {
				t.Errorf("two.go was published without an index with %q", cold[two])
			}

			s.openIndexAfterBuild(context.Background(), buildColdIndex(t, root, snap), nil, "", 0)

			awaitLoaded(t, "the real type error", func() bool {
				return containsMessage(lastPublication(out.publications(t)[app]), `"real"`)
			})
			done := out.publications(t)
			if got := lastPublication(done[app]); len(got) != 1 {
				t.Errorf("app.go = %q, want only the real type error", got)
			}
			if got := lastPublication(done[two]); len(got) != 0 {
				t.Errorf("two.go = %q, want none", got)
			}
			assertNoConsequences(t, done)
		})
	}
}
