package server

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

// publishWait bounds how long a test waits for a notification.
const publishWait = 60 * time.Second

// publishLog collects the textDocument/publishDiagnostics and
// window/showMessage notifications a server writes.
type publishLog struct {
	mu      sync.Mutex
	pending bytes.Buffer
	all     []protocol.PublishDiagnosticsParams
	shown   []string
	changed chan struct{}
}

// Write implements io.Writer, splitting the stream back into messages.
func (l *publishLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending.Write(p)
	for l.next() {
	}
	select {
	case l.changed <- struct{}{}:
	default:
	}
	return len(p), nil
}

// next consumes one complete message from pending.
func (l *publishLog) next() bool {
	data := l.pending.Bytes()
	header, rest, ok := bytes.Cut(data, []byte("\r\n\r\n"))
	if !ok {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(string(header), "Content-Length:")))
	if err != nil || len(rest) < n {
		return false
	}
	body := slices.Clone(rest[:n])
	l.pending.Next(len(header) + 4 + n)

	var msg struct {
		Method string `json:"method"`
	}
	if err := protocol.Unmarshal(body, &msg); err != nil {
		return true
	}
	if msg.Method == protocol.MethodWindowShowMessage {
		var shown struct {
			Params protocol.ShowMessageParams `json:"params"`
		}
		if err := protocol.Unmarshal(body, &shown); err == nil {
			l.shown = append(l.shown, shown.Params.Message)
		}
	}
	if msg.Method != protocol.MethodTextDocumentPublishDiagnostics {
		return true
	}
	var full struct {
		Params protocol.PublishDiagnosticsParams `json:"params"`
	}
	if err := protocol.Unmarshal(body, &full); err == nil {
		l.all = append(l.all, full.Params)
	}
	return true
}

// messages returns every message shown so far.
func (l *publishLog) messages() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.shown)
}

// forFile returns every publish for file so far.
func (l *publishLog) forFile(file string) []protocol.PublishDiagnosticsParams {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []protocol.PublishDiagnosticsParams
	for _, p := range l.all {
		if p.URI == uri.File(file) {
			out = append(out, p)
		}
	}
	return out
}

// await waits until the latest publish for file satisfies ok, and returns it.
func (l *publishLog) await(t *testing.T, file, what string, ok func(protocol.PublishDiagnosticsParams) bool) protocol.PublishDiagnosticsParams {
	t.Helper()
	deadline := time.After(publishWait)
	for {
		if all := l.forFile(file); len(all) > 0 && ok(all[len(all)-1]) {
			return all[len(all)-1]
		}
		select {
		case <-l.changed:
		case <-deadline:
			t.Fatalf("no publish for %s %s; got %+v", file, what, l.forFile(file))
		}
	}
}

func sources(p protocol.PublishDiagnosticsParams) []string {
	out := make([]string, len(p.Diagnostics))
	for i := range p.Diagnostics {
		out[i], _ = p.Diagnostics[i].Source.Get()
	}
	slices.Sort(out)
	return out
}

func hasSources(want ...string) func(protocol.PublishDiagnosticsParams) bool {
	return func(p protocol.PublishDiagnosticsParams) bool { return slices.Equal(sources(p), want) }
}

// newAnalysisServer builds a server over a temporary module holding files,
// with a short analysis delay, and returns the module root.
func newAnalysisServer(t *testing.T, files map[string]string) (*Server, *publishLog, string) {
	t.Helper()
	module := map[string]string{goModName: "module example.com/m\n\ngo 1.26\n"}
	maps.Copy(module, files)
	root, err := filepath.EvalSymlinks(writeModule(t, module))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	idx, _ := newIndex(t, snap, root)

	// Served only now, so that its cleanup drains what is under way before
	// the database is closed.
	log := &publishLog{changed: make(chan struct{}, 1)}
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, log)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	s.analyzers.quiet = 20 * time.Millisecond
	installIndex(t, s, snap, root, idx)
	return s, log, root
}

func didOpenFile(t *testing.T, s *Server, path, text string) {
	t.Helper()
	err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Version: 1, Text: text},
	}))
	if err != nil {
		t.Fatalf("didOpen: %v", err)
	}
}

func didChangeFile(t *testing.T, s *Server, path string, version int32, text string) {
	t.Helper()
	err := s.handleDidChange(context.Background(), mustMarshal(t, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Version:                version,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: text},
		},
	}))
	if err != nil {
		t.Fatalf("didChange: %v", err)
	}
}

const printfSource = "package m\n\nimport \"fmt\"\n\nfunc F() {\n\tfmt.Printf(\"%d\", \"x\")\n}\n"

func TestAnalysis_PublishesFindingsWithDocumentVersion(t *testing.T) {
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": printfSource})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, printfSource)

	got := log.await(t, file, "with the printf finding", hasSources("printf"))
	if v, ok := got.Version.Get(); !ok || v != 1 {
		t.Errorf("version = %d, %v, want 1", v, ok)
	}
	d := got.Diagnostics[0]
	if d.Severity != protocol.DiagnosticSeverityWarning || d.Code != protocol.String("default") {
		t.Errorf("severity, code = %v, %v", d.Severity, d.Code)
	}
	if !strings.HasSuffix(string(d.CodeDescription.Href), "/passes/printf") {
		t.Errorf("code description = %q", d.CodeDescription.Href)
	}
	// Type errors are published first, without waiting for analyzers.
	if first := log.forFile(file)[0]; len(first.Diagnostics) != 0 {
		t.Errorf("first publish = %+v, want the clean type-check", first.Diagnostics)
	}
}

// TestAnalysis_PublishesFindingsThatNeedNoFactsFirst opens a file whose
// dependencies still have to be analyzed for the printf check.
func TestAnalysis_PublishesFindingsThatNeedNoFactsFirst(t *testing.T) {
	const src = "package m\n\nimport \"fmt\"\n\nfunc F(s []int) {\n\tfor i, _ := range s {\n\t\tfmt.Printf(\"%s\", i)\n\t}\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": src})
	// Without the machine's store, the facts of fmt are not already known.
	s.depExportCAS = nil
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "with both findings", hasSources("printf", "simplifyrange"))
	if !slices.ContainsFunc(log.forFile(file), hasSources("simplifyrange")) {
		t.Errorf("no publish held only the finding that needs no facts: %+v", log.forFile(file))
	}
	waitAnalyzed(t, s)
	if last := log.forFile(file); !hasSources("printf", "simplifyrange")(last[len(last)-1]) {
		t.Errorf("last publish = %+v, want both findings", last[len(last)-1])
	}
}

func TestAnalysis_RecheckOfUnchangedContentKeepsFindings(t *testing.T) {
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": printfSource})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, printfSource)
	log.await(t, file, "with the printf finding", hasSources("printf"))
	before := len(log.forFile(file))

	s.workspace().engine.Invalidate(root)
	log.await(t, file, "from the recheck", func(protocol.PublishDiagnosticsParams) bool {
		return len(log.forFile(file)) > before
	})
	for _, p := range log.forFile(file)[before:] {
		if !hasSources("printf")(p) {
			t.Errorf("a recheck of unchanged content published %+v", p.Diagnostics)
		}
	}
}

func TestAnalysis_EditDropsStaleFindings(t *testing.T) {
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": printfSource})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, printfSource)
	log.await(t, file, "with the printf finding", hasSources("printf"))

	fixed := strings.Replace(printfSource, `"%d"`, `"%s"`, 1)
	didChangeFile(t, s, file, 2, fixed)
	log.await(t, file, "clean at version 2", func(p protocol.PublishDiagnosticsParams) bool {
		v, _ := p.Version.Get()
		return v == 2 && len(p.Diagnostics) == 0
	})
	for _, p := range log.forFile(file) {
		if v, _ := p.Version.Get(); v == 2 && len(p.Diagnostics) != 0 {
			t.Errorf("version 2 was published with findings of version 1: %+v", p.Diagnostics)
		}
	}
}

// TestAnalysis_EditDuringQuietPeriodSkipsOldContent edits before analyzers
// run: only the final content may ever be reported on.
func TestAnalysis_EditDuringQuietPeriodSkipsOldContent(t *testing.T) {
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": printfSource})
	s.analyzers.quiet = 500 * time.Millisecond
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, printfSource)
	log.await(t, file, "from the type-check", func(protocol.PublishDiagnosticsParams) bool { return true })

	ranged := "package m\n\nfunc F(s []int) {\n\tfor i, _ := range s {\n\t\tprintln(i)\n\t}\n}\n"
	didChangeFile(t, s, file, 2, ranged)
	log.await(t, file, "with the range finding", hasSources("simplifyrange"))
	for _, p := range log.forFile(file) {
		if slices.Contains(sources(p), "printf") {
			t.Errorf("the replaced content was reported on: %+v", p)
		}
	}
}

func TestAnalysis_TypeErrorFixMergesIntoTypeError(t *testing.T) {
	const src = "package m\n\nfunc F() {\n\tx := 1\n\tx := 2\n\t_ = x\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": src})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	got := log.await(t, file, "with the type error", hasSources("compiler"))

	var actions []protocol.CodeAction
	deadline := time.After(publishWait)
	for len(actions) == 0 {
		actions = codeActions(t, s, file, got.Diagnostics)
		select {
		case <-log.changed:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatal("no quick fix for the type error")
		}
	}
	if actions[0].Title != "Change ':=' to '='" {
		t.Errorf("action = %q", actions[0].Title)
	}
	if n := len(log.forFile(file)[len(log.forFile(file))-1].Diagnostics); n != 1 {
		t.Errorf("got %d diagnostics, want the finding merged into the type error", n)
	}
}

func codeActions(t *testing.T, s *Server, file string, diags []protocol.Diagnostic) []protocol.CodeAction {
	t.Helper()
	res, err := s.handleCodeAction(context.Background(), mustMarshal(t, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
		Context: protocol.CodeActionContext{
			Diagnostics: diags,
			Only:        []protocol.CodeActionKind{protocol.CodeActionKindQuickFix},
		},
	}))
	if err != nil {
		t.Fatalf("codeAction: %v", err)
	}
	actions, ok := res.([]protocol.CodeAction)
	if !ok {
		t.Fatalf("codeAction returned %T", res)
	}
	return actions
}

func TestAnalysis_QuickFix(t *testing.T) {
	const src = "package m\n\nfunc F(s []int) {\n\tfor i, _ := range s {\n\t\tprintln(i)\n\t}\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": src})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	got := log.await(t, file, "with the range finding", hasSources("simplifyrange"))
	if tags := got.Diagnostics[0].Tags.Slice(); !slices.Equal(tags, []protocol.DiagnosticTag{protocol.DiagnosticTagUnnecessary}) {
		t.Errorf("tags = %v, want unnecessary", tags)
	}

	actions := codeActions(t, s, file, got.Diagnostics)
	if len(actions) != 1 {
		t.Fatalf("got %d actions, want 1", len(actions))
	}
	edits := actions[0].Edit.Changes[uri.File(file)]
	want := protocol.Range{Start: protocol.Position{Line: 3, Character: 6}, End: protocol.Position{Line: 3, Character: 9}}
	if len(edits) != 1 || edits[0].Range != want || edits[0].NewText != "" {
		t.Errorf("edits = %+v, want the removal of %+v", edits, want)
	}

	// The fix is no longer offered once the content it was computed for is
	// gone.
	didChangeFile(t, s, file, 2, "package m\n\nfunc F() {}\n")
	if actions := codeActions(t, s, file, got.Diagnostics); len(actions) != 0 {
		t.Errorf("got %+v for changed content, want none", actions)
	}
}

func TestAnalysis_SettingsDisableAnalyzers(t *testing.T) {
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": printfSource})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, printfSource)
	log.await(t, file, "with the printf finding", hasSources("printf"))

	s.SetAnalyses(map[string]bool{"printf": false})
	log.await(t, file, "without findings", func(p protocol.PublishDiagnosticsParams) bool { return len(p.Diagnostics) == 0 })

	s.SetAnalyses(nil)
	log.await(t, file, "with the printf finding again", hasSources("printf"))
}

func TestAnalysis_CloseReleasesFindings(t *testing.T) {
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": printfSource})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, printfSource)
	log.await(t, file, "with the printf finding", hasSources("printf"))

	err := s.handleDidClose(context.Background(), mustMarshal(t, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
	}))
	if err != nil {
		t.Fatalf("didClose: %v", err)
	}
	if n := s.analyzers.unitCount(); n != 0 {
		t.Errorf("%d packages still hold analysis results after the last close", n)
	}
	log.await(t, file, "cleared", func(p protocol.PublishDiagnosticsParams) bool { return len(p.Diagnostics) == 0 })
}

// Every file of a package with an open one shows its findings, hints only
// while it is open, and they are withdrawn with the package's last open file.
func TestAnalysis_ClosedFilesOfAnOpenPackage(t *testing.T) {
	const (
		other = "package m\n\nimport \"fmt\"\n\nfunc G() {\n\tfor i := 0; i < 3; i++ {\n\t\tfmt.Printf(\"%d %d\", i)\n\t}\n}\n"
		xtest = "package m_test\n\nimport \"fmt\"\n\nfunc %s() { fmt.Printf(\"%%d\", \"x\") }\n\nvar _ = %[1]s\n"
	)
	files := map[string]string{
		"a.go": printfSource, "b.go": other,
		"c_test.go": fmt.Sprintf(xtest, "c"), "d_test.go": fmt.Sprintf(xtest, "d"),
	}
	s, log, root := newAnalysisServer(t, files)
	path := func(name string) string { return filepath.Join(root, name) }
	closeFile := func(name string) {
		err := s.handleDidClose(context.Background(), mustMarshal(t, &protocol.DidCloseTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path(name))},
		}))
		if err != nil {
			t.Fatalf("didClose: %v", err)
		}
	}
	clean := func(p protocol.PublishDiagnosticsParams) bool { return len(p.Diagnostics) == 0 }

	didOpenFile(t, s, path("a.go"), printfSource)
	log.await(t, path("b.go"), "closed, without its hint", hasSources("printf"))

	didOpenFile(t, s, path("b.go"), other)
	log.await(t, path("b.go"), "open, with its hint", hasSources("printf", "rangeint"))
	closeFile("b.go")
	log.await(t, path("b.go"), "closed again, its package open", hasSources("printf"))

	// The external test package is another one, open or not on its own.
	didOpenFile(t, s, path("c_test.go"), files["c_test.go"])
	log.await(t, path("d_test.go"), "of the external test package", hasSources("printf"))
	closeFile("c_test.go")
	log.await(t, path("d_test.go"), "with its package closed", clean)
	waitAnalyzed(t, s)
	log.await(t, path("b.go"), "with its own package still open", hasSources("printf"))

	closeFile("a.go")
	log.await(t, path("a.go"), "after the last close", clean)
	log.await(t, path("b.go"), "after the last close", clean)
}

// TestAnalysis_DependencyChangeRunsAgain covers a finding that depends on a
// fact of another package, which changes while the open file does not.
func TestAnalysis_DependencyChangeRunsAgain(t *testing.T) {
	const src = "package m\n\nimport \"example.com/m/base\"\n\nfunc F() {\n\tbase.Old()\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{
		"a.go":         src,
		"base/base.go": "package base\n\n// Old does nothing.\nfunc Old() {}\n",
	})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "from the type-check", func(protocol.PublishDiagnosticsParams) bool { return true })
	waitAnalyzed(t, s)

	writeTempFile(t, filepath.Join(root, "base"), "base.go",
		"package base\n\n// Old does nothing.\n//\n// Deprecated: do nothing yourself.\nfunc Old() {}\n")
	s.analyzers.dependenciesChanged([]string{root})
	s.workspace().engine.InvalidateDependency([]string{root})

	log.await(t, file, "with the deprecation", hasSources("deprecated"))
}

// waitAnalyzed waits until every package with an open file has been
// analyzed.
func waitAnalyzed(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(publishWait)
	for !s.analyzers.idle() {
		if time.Now().After(deadline) {
			t.Fatal("analysis did not finish")
		}
		<-time.After(5 * time.Millisecond)
	}
}

func TestAnalysis_QuickFixDeletesAnUnusedDeclaration(t *testing.T) {
	const src = "package m\n\nimport \"strings\"\n\nfunc unused() string { return strings.ToUpper(\"x\") }\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": src})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	got := log.await(t, file, "with the unused function", hasSources("unusedfunc"))

	actions := codeActions(t, s, file, got.Diagnostics)
	if len(actions) != 1 || actions[0].Title != `Delete function "unused"` {
		t.Fatalf("actions = %+v, want the deletion", actions)
	}
	if got := applyTextEdits(t, []byte(src), actions[0].Edit.Changes[uri.File(file)]); got != "package m\n" {
		t.Errorf("result = %q, want the import gone with the function", got)
	}
}

// S1024 is reported only for a module whose Go version has time.Until, which
// the checked package has to say.
func TestAnalysis_StaticcheckSetting(t *testing.T) {
	const src = "package m\n\nimport \"time\"\n\nfunc F(t time.Time) time.Duration {\n\treturn t.Sub(time.Now())\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": src})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "with the S1024 finding", hasSources("S1024"))

	off, on := false, true
	s.SetStaticcheck(&off)
	log.await(t, file, "without findings", func(p protocol.PublishDiagnosticsParams) bool { return len(p.Diagnostics) == 0 })

	s.SetStaticcheck(&on)
	log.await(t, file, "with every check's findings", hasSources("S1024", "ST1000"))
}

func (a *analyzerScheduler) unitCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.units)
}

// idle reports whether no analysis is scheduled or running.
func (a *analyzerScheduler) idle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.units {
		if u.pending {
			return false
		}
	}
	return true
}
