package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// newActionServer builds a Server over a temporary module holding files, for
// a client with the given code action capabilities.
func newActionServer(t *testing.T, files map[string]string, client codeActionClient) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	writeTempFile(t, root, "go.mod", "module example.com/a\n\ngo 1.26\n")
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	s.actionClient.Store(&client)
	// Cross-package actions are listed however slow the machine is; the
	// deferral has tests of its own.
	s.calleeWait = time.Minute
	indexActionServer(t, s, snap, root)
	return s, root
}

// indexActionServer gives s the facts index, without which a package cannot
// be checked against another of the workspace.
func indexActionServer(t *testing.T, s *Server, snap *graph.Snapshot, root string) {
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
	relative := RelativeIndexPaths(root)
	if _, err := index.Build(context.Background(), snap, db, cas, &index.Options{RelativePaths: relative}); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	s.idx.Store(&indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)})
}

// spanOf returns the range of target's first occurrence in the file.
func spanOf(t *testing.T, path, target string) protocol.Range {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	i := bytes.Index(text, []byte(target))
	if i < 0 {
		t.Fatalf("%q not in %s", target, path)
	}
	rng, ok := offsetRangeToLSP(text, i, i+len(target))
	if !ok {
		t.Fatalf("no range for %q", target)
	}
	return rng
}

func codeActionsAt(t *testing.T, s *Server, path string, rng protocol.Range, ctx protocol.CodeActionContext) []protocol.CodeAction {
	t.Helper()
	raw, err := protocol.Marshal(&protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
		Range:        rng,
		Context:      ctx,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	res, err := s.handleCodeAction(context.Background(), raw)
	if err != nil {
		t.Fatalf("handleCodeAction: %v", err)
	}
	actions, ok := res.([]protocol.CodeAction)
	if !ok && res != nil {
		t.Fatalf("handleCodeAction returned %T", res)
	}
	return actions
}

func resolveAction(s *Server, a *protocol.CodeAction) (*protocol.CodeAction, error) {
	raw, err := protocol.Marshal(a)
	if err != nil {
		return nil, err
	}
	res, err := s.handleCodeActionResolve(context.Background(), raw)
	if err != nil {
		return nil, err
	}
	out, ok := res.(*protocol.CodeAction)
	if !ok {
		return nil, fmt.Errorf("resolve returned %T", res)
	}
	return out, nil
}

func actionTitled(t *testing.T, actions []protocol.CodeAction, title string) protocol.CodeAction {
	t.Helper()
	i := slices.IndexFunc(actions, func(a protocol.CodeAction) bool { return a.Title == title })
	if i < 0 {
		var got []string
		for i := range actions {
			got = append(got, actions[i].Title)
		}
		t.Fatalf("no action %q in %q", title, got)
	}
	return actions[i]
}

func applyFileEdits(t *testing.T, path string, edits []protocol.TextEdit) {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(applyTextEdits(t, text, edits)), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// applyWorkspaceEdit writes edit to disk and fails unless the module then
// builds.
func applyWorkspaceEdit(t *testing.T, root string, edit *protocol.WorkspaceEdit) {
	t.Helper()
	if edit == nil {
		t.Fatal("no edit")
	}
	for u, edits := range edit.Changes {
		applyFileEdits(t, u.FsPath(), edits)
	}
	for _, change := range edit.DocumentChanges {
		doc, ok := change.(*protocol.TextDocumentEdit)
		if !ok {
			continue // a CreateFile; writing its content below creates it
		}
		var edits []protocol.TextEdit
		for _, e := range doc.Edits {
			te, ok := e.(*protocol.TextEdit)
			if !ok {
				t.Fatalf("unexpected edit %T", e)
			}
			edits = append(edits, *te)
		}
		applyFileEdits(t, doc.TextDocument.URI.FsPath(), edits)
	}
	// Compiling, test files included, is all it takes; nothing is linked.
	cmd := exec.Command("go", "list", "-export", "-test", "./...")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("result does not build: %v\n%s", err, out)
	}
}

const actionFixture = `package p

import "fmt"

func Show(a int, unused string) {
	total := a * 2
	fmt.Println(total)
}
`

func actionFiles() map[string]string {
	return map[string]string{
		"p/p.go":      actionFixture,
		"q/q.go":      "package q\n\nimport \"example.com/a/p\"\n\nfunc Run() { p.Show(1, \"x\") }\n",
		"r/r_test.go": "package r_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/a/p\"\n)\n\nfunc TestShow(*testing.T) { p.Show(2, \"y\") }\n",
		"r/r.go":      "package r\n",
	}
}

func TestHandleCodeAction_ResolveComputesTheEdit(t *testing.T) {
	s, root := newActionServer(t, actionFiles(), codeActionClient{resolve: true, documentChanges: true, createFile: true})
	path := filepath.Join(root, "p", "p.go")

	a := actionTitled(t, codeActionsAt(t, s, path, spanOf(t, path, "a * 2"), protocol.CodeActionContext{}), "Extract variable")
	if a.Edit != nil || len(a.Data) == 0 {
		t.Fatalf("action = %+v, want data and no edit", a)
	}
	resolved, err := resolveAction(s, &a)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	applyWorkspaceEdit(t, root, resolved.Edit)
}

func TestHandleCodeAction_EditsWithoutResolveSupport(t *testing.T) {
	s, root := newActionServer(t, actionFiles(), codeActionClient{})
	path := filepath.Join(root, "p", "p.go")

	a := actionTitled(t, codeActionsAt(t, s, path, spanOf(t, path, "a * 2"), protocol.CodeActionContext{}), "Extract variable")
	if a.Edit == nil || len(a.Edit.Changes) != 1 || len(a.Data) != 0 {
		t.Fatalf("action = %+v, want changes and no data", a)
	}
	applyWorkspaceEdit(t, root, a.Edit)
}

func TestHandleCodeAction_RemoveParameterAcrossPackages(t *testing.T) {
	s, root := newActionServer(t, actionFiles(), codeActionClient{resolve: true, documentChanges: true})
	path := filepath.Join(root, "p", "p.go")

	a := actionTitled(t, codeActionsAt(t, s, path, spanOf(t, path, "unused"), protocol.CodeActionContext{}), "Remove unused parameter")
	resolved, err := resolveAction(s, &a)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := len(resolved.Edit.DocumentChanges); got != 3 {
		t.Fatalf("edited %d files, want the declaration, its caller and its external test", got)
	}
	applyWorkspaceEdit(t, root, resolved.Edit)
}

func TestHandleCodeAction_RemoveParameterSeesUnsavedCallers(t *testing.T) {
	files := actionFiles()
	files["s/s.go"] = "package s\n"
	s, root := newActionServer(t, files, codeActionClient{resolve: true, documentChanges: true})
	path := filepath.Join(root, "p", "p.go")
	caller := filepath.Join(root, "s", "s.go")
	unsaved := "package s\n\nimport \"example.com/a/p\"\n\nfunc Also() { p.Show(3, \"z\") }\n"
	openDoc(t, s, caller, unsaved)

	a := actionTitled(t, codeActionsAt(t, s, path, spanOf(t, path, "unused"), protocol.CodeActionContext{}), "Remove unused parameter")
	resolved, err := resolveAction(s, &a)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	found := slices.ContainsFunc(resolved.Edit.DocumentChanges, func(c protocol.DocumentChange) bool {
		doc, ok := c.(*protocol.TextDocumentEdit)
		return ok && doc.TextDocument.URI == uri.File(caller) && doc.TextDocument.Version != nil
	})
	if !found {
		t.Fatalf("the unsaved caller is not edited: %+v", resolved.Edit.DocumentChanges)
	}
}

func TestHandleCodeAction_ExtractToNewFileNeedsFileCreation(t *testing.T) {
	const title = "Extract declarations to new file"
	for _, createFile := range []bool{false, true} {
		t.Run(fmt.Sprint(createFile), func(t *testing.T) {
			s, root := newActionServer(t, actionFiles(), codeActionClient{documentChanges: true, createFile: createFile})
			path := filepath.Join(root, "p", "p.go")

			actions := codeActionsAt(t, s, path, spanOf(t, path, "Show"), protocol.CodeActionContext{})
			offered := slices.ContainsFunc(actions, func(a protocol.CodeAction) bool { return a.Title == title })
			if offered != createFile {
				t.Fatalf("offered = %v, want %v", offered, createFile)
			}
			if createFile {
				applyWorkspaceEdit(t, root, actionTitled(t, actions, title).Edit)
				if _, err := os.Stat(filepath.Join(root, "p", "show.go")); err != nil {
					t.Fatalf("new file: %v", err)
				}
			}
		})
	}
}

func TestHandleCodeAction_Filtering(t *testing.T) {
	s, root := newActionServer(t, actionFiles(), codeActionClient{resolve: true})
	path := filepath.Join(root, "p", "p.go")
	rng := spanOf(t, path, "a * 2")

	kinds := func(ctx protocol.CodeActionContext) []protocol.CodeActionKind {
		var out []protocol.CodeActionKind
		actions := codeActionsAt(t, s, path, rng, ctx)
		for i := range actions {
			out = append(out, *actions[i].Kind)
		}
		return out
	}
	only := kinds(protocol.CodeActionContext{Only: []protocol.CodeActionKind{"refactor.extract"}})
	if len(only) == 0 || slices.ContainsFunc(only, func(k protocol.CodeActionKind) bool { return !strings.HasPrefix(string(k), "refactor.extract.") }) {
		t.Errorf("only refactor.extract = %v", only)
	}
	if got := kinds(protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindAutomatic}); len(got) != 0 {
		t.Errorf("automatic request = %v, want only quick fixes (none here)", got)
	}
	if got := kinds(protocol.CodeActionContext{Only: []protocol.CodeActionKind{protocol.CodeActionKindSourceOrganizeImports}}); len(got) != 0 {
		t.Errorf("organize imports on a tidy file = %v", got)
	}
}

func TestHandleCodeActionResolve_RefusesAChangedFile(t *testing.T) {
	s, root := newActionServer(t, actionFiles(), codeActionClient{resolve: true})
	path := filepath.Join(root, "p", "p.go")
	a := actionTitled(t, codeActionsAt(t, s, path, spanOf(t, path, "a * 2"), protocol.CodeActionContext{}), "Extract variable")

	openDoc(t, s, path, "// Edited.\n"+actionFixture)
	if _, err := resolveAction(s, &a); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("resolve = %v, want the file reported as changed", err)
	}
}

func TestHandleCodeActionResolve_PassesThroughAResolvedAction(t *testing.T) {
	s, _ := newActionServer(t, map[string]string{"p/p.go": "package p\n"}, codeActionClient{})
	raw, err := json.Marshal(map[string]any{"title": "Organize Imports"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	res, err := s.handleCodeActionResolve(context.Background(), raw)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if a, ok := res.(*protocol.CodeAction); !ok || a.Title != "Organize Imports" {
		t.Fatalf("resolve = %#v", res)
	}
}

// TestHandleCodeAction_LatencyOnALargeFile guards the budget a request made
// on every cursor move has to stay within.
func TestHandleCodeAction_LatencyOnALargeFile(t *testing.T) {
	var b strings.Builder
	b.WriteString("package p\n\nimport (\n\t\"strings\"\n\n\t\"example.com/a/q\"\n)\n\ntype T struct{ A, B int }\n")
	b.WriteString("\nfunc helper(s string) string { return s + \"!\" }\n\nfunc useHelper(s string) string { return helper(q.Join(s, \"y\")) }\n")
	for i := range 600 {
		fmt.Fprintf(&b, "\nfunc F%d(s string, n int) string {\n\tv := T{A: n}\n\tfor i := range n {\n\t\tif i > v.A {\n\t\t\ts += strings.Repeat(\"x\", i)\n\t\t} else {\n\t\t\ts = strings.TrimSpace(s)\n\t\t}\n\t}\n\treturn s\n}\n", i)
	}
	files := map[string]string{"p/p.go": b.String(), "q/q.go": "package q\n\nfunc Join(a, b string) string { return a + b }\n"}
	s, root := newActionServer(t, files, codeActionClient{resolve: true, documentChanges: true, createFile: true})
	path := filepath.Join(root, "p", "p.go")
	rng := spanOf(t, path, "strings.Repeat(\"x\", i)")
	codeActionsAt(t, s, path, rng, protocol.CodeActionContext{}) // check the package once
	// Inlining is planned while listing, which reads the callee's package.
	local := spanOf(t, path, "helper(q.Join(s, \"y\"))")
	foreign := spanOf(t, path, "q.Join(s, \"y\")")
	for _, at := range []protocol.Range{local, foreign} {
		offered := codeActionsAt(t, s, path, at, protocol.CodeActionContext{})
		if !slices.ContainsFunc(offered, func(a protocol.CodeAction) bool { return strings.HasPrefix(a.Title, "Inline call") }) {
			t.Fatalf("inlining is not offered at %v", at)
		}
	}

	// The budget is 20ms; the race detector these tests run under slows the
	// handler many times over.
	limit := 20 * time.Millisecond
	if raceEnabled {
		limit = 400 * time.Millisecond
	}
	invoked := protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindInvoked}
	for _, tc := range []struct {
		name string
		at   protocol.Range
		ctx  protocol.CodeActionContext
	}{
		{"cursor move", rng, protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindAutomatic}},
		{"refactorings", rng, protocol.CodeActionContext{Only: []protocol.CodeActionKind{"refactor"}}},
		{"everything", rng, invoked},
		{"call within the package", local, invoked},
		{"call into another package", foreign, invoked},
	} {
		var took []time.Duration
		for range 40 {
			start := time.Now()
			codeActionsAt(t, s, path, tc.at, tc.ctx)
			took = append(took, time.Since(start))
		}
		slices.Sort(took)
		p95 := took[len(took)*95/100]
		t.Logf("%s on %d bytes: p50 %v, p95 %v", tc.name, b.Len(), took[len(took)/2], p95)
		if p95 > limit {
			t.Errorf("%s: p95 = %v, want under %v", tc.name, p95, limit)
		}
	}
}
