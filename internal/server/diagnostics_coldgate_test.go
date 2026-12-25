package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/rpc"
)

// TestPublishDiagnostics_SuppressesColdGateImportDiag pins B1: a partial
// result, checked while the cold-build gate (see coldGateMissMarker) left an
// import unresolved, publishes neither the import's failure nor any other type
// error, which may follow from it, but keeps the syntax errors.
func TestPublishDiagnostics_SuppressesColdGateImportDiag(t *testing.T) {
	var out bytes.Buffer
	pr, pw := io.Pipe()
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))

	done := make(chan struct{})
	go func() {
		_ = rpcServer.Serve(context.Background(), pr, &out)
		close(done)
	}()
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	<-done

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	file := filepath.Join(t.TempDir(), "a.go")
	s.overlay.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(file), Version: 1, Text: "package a\n"},
	})
	// s.idx is left nil: the facts index is not ready.

	res := &check.Result{
		PkgPath: "example.com/coldgatediag/a",
		Dir:     filepath.Dir(file),
		Files:   []string{file},
		Diags: []check.Diag{
			{
				File: file, StartLine: 1, StartCol: 0, EndLine: 1, EndCol: 10,
				Message:  "could not import example.com/coldgatediag/b (" + coldGateMissMarker + ": example.com/coldgatediag/b)",
				Severity: check.SeverityError,
			},
			{
				File: file, StartLine: 2, StartCol: 0, EndLine: 2, EndCol: 5,
				Message:  "undefined: Foo",
				Severity: check.SeverityError,
			},
		},
	}
	res.Partial = true
	res.Diags = append(res.Diags, check.Diag{
		File: file, StartLine: 3, StartCol: 0, EndLine: 3, EndCol: 1,
		Message: "expected declaration", Severity: check.SeverityError, Source: check.SourceSyntax,
	})
	s.publishDiagnostics(res)

	written := out.String()
	if strings.Contains(written, coldGateMissMarker) {
		t.Errorf("published diagnostics contain the cold-gate marker, want it suppressed while the index is not ready: %s", written)
	}
	if strings.Contains(written, "undefined: Foo") {
		t.Errorf("published diagnostics contain a type error that may follow from the import, want it withheld: %s", written)
	}
	if !strings.Contains(written, "expected declaration") {
		t.Errorf("published diagnostics do not contain the syntax error, want it kept: %s", written)
	}
}

// TestPublishDiagnostics_KeepsColdGateImportDiagOnceIndexReady is the
// guardrail half of TestPublishDiagnostics_SuppressesColdGateImportDiag:
// once s.idx is installed (index ready), the identical diagnostic text
// must publish normally -- withholding is scoped to partial results of the
// cold-build window, never a general-purpose message suppression, so a
// package that is STILL unresolvable once the index is ready must keep
// surfacing it.
func TestPublishDiagnostics_KeepsColdGateImportDiagOnceIndexReady(t *testing.T) {
	var out bytes.Buffer
	pr, pw := io.Pipe()
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))

	done := make(chan struct{})
	go func() {
		_ = rpcServer.Serve(context.Background(), pr, &out)
		close(done)
	}()
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	<-done

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	file := filepath.Join(t.TempDir(), "a.go")
	s.overlay.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(file), Version: 1, Text: "package a\n"},
	})
	s.idx.Store(&indexState{}) // index ready (fields unused by publishDiagnostics)

	res := &check.Result{
		PkgPath: "example.com/coldgatediag/a",
		Dir:     filepath.Dir(file),
		Files:   []string{file},
		Diags: []check.Diag{
			{
				File: file, StartLine: 1, StartCol: 0, EndLine: 1, EndCol: 10,
				Message:  "could not import example.com/coldgatediag/b (" + coldGateMissMarker + ": example.com/coldgatediag/b)",
				Severity: check.SeverityError,
			},
		},
	}
	s.publishDiagnostics(res)

	written := out.String()
	if !strings.Contains(written, coldGateMissMarker) {
		t.Errorf("published diagnostics dropped the import-failure diagnostic once the index is ready, want it kept: %s", written)
	}
}

// TestPublishDiagnostics_ColdGateOnlyDiagPublishesNothing pins the
// unused-import regression this suite fixes: go/types never reports
// "imported and not used" for an import it failed to resolve in the first
// place (confirmed via a standalone types.Config.Check run against a
// failing importer -- it reports only the import failure), so a file whose
// sole diagnostic this recheck found is cold-gate-suppressed must not be
// reported as clean. Before the fix, publishDiagnostics treated a file with
// no diagnostics left after filtering exactly like a genuinely clean file
// and sent an explicit empty publishDiagnostics notification for it,
// permanently hiding the real "imported and not used" diagnostic the next,
// index-ready recheck would otherwise have reported -- since
// waitForDiagnostics-style callers act on the first notification for a URI,
// not the first accurate one.
func TestPublishDiagnostics_ColdGateOnlyDiagPublishesNothing(t *testing.T) {
	var out bytes.Buffer
	pr, pw := io.Pipe()
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))

	done := make(chan struct{})
	go func() {
		_ = rpcServer.Serve(context.Background(), pr, &out)
		close(done)
	}()
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	<-done

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	file := filepath.Join(t.TempDir(), "unusedimport.go")
	s.overlay.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(file), Version: 1, Text: "package unusedimport\n\nimport \"fmt\"\n"},
	})
	// s.idx is left nil: the facts index is not ready, so "fmt" itself is
	// gated -- go/types then reports only the import failure, never the
	// unused-import diagnostic a fully resolved import would have produced.

	res := &check.Result{
		PkgPath: "example.com/unusedimport",
		Dir:     filepath.Dir(file),
		Files:   []string{file},
		Diags: []check.Diag{
			{
				File: file, StartLine: 2, StartCol: 0, EndLine: 2, EndCol: 12,
				Message:  "could not import fmt (" + coldGateMissMarker + ": fmt)",
				Severity: check.SeverityError,
			},
		},
	}
	res.Partial = true
	s.publishDiagnostics(res)

	if written := out.String(); written != "" {
		t.Errorf("publishDiagnostics sent a notification for a file whose only diagnostic was cold-gate-suppressed, want none until a real recheck: %s", written)
	}
}

// A syntax error published by a partial result must not outlive the error:
// the next partial result without it says so, while a file never spoken of
// stays unspoken of.
func TestPublishDiagnostics_PartialResultClearsAFixedSyntaxError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, coldFiles("app", coldAppFiles))
	s, _, out := newPublishingServer(t, root)
	syntax := filepath.Join(root, "app", "syntax.go")
	dot := filepath.Join(root, "app", "dot.go")
	partial := func(diags ...check.Diag) *check.Result {
		return &check.Result{PkgPath: "example.com/cold/app", Dir: filepath.Dir(syntax), Files: []string{dot, syntax}, Diags: diags, Partial: true}
	}

	s.publishDiagnostics(partial(check.Diag{File: syntax, Message: "expected operand", Source: check.SourceSyntax}))
	s.publishDiagnostics(partial())

	published := out.publications(t)
	if got := published[syntax]; len(got) != 2 || len(got[1]) != 0 {
		t.Errorf("syntax.go publications = %q, want the syntax error and then none", got)
	}
	if got := published[dot]; len(got) != 0 {
		t.Errorf("dot.go publications = %q, want none", got)
	}
}

// A result for only the edited files of a unit, published ahead of the unit's,
// must not clear what was published for the others, and the next result for
// the unit must still clear them.
func TestPublishDiagnostics_SubsetKeepsTheOtherFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, coldFiles("app", coldAppFiles))
	s, _, out := newPublishingServer(t, root)
	edited := filepath.Join(root, "app", "syntax.go")
	other := filepath.Join(root, "app", "dot.go")
	for _, file := range []string{edited, other} {
		openFromDisk(t, s, file)
	}
	s.workspace().engine.Wait()
	s.idx.Store(&indexState{})
	before := out.publications(t)

	result := func(subset bool, files []string, diags ...check.Diag) *check.Result {
		return &check.Result{PkgPath: "example.com/cold/app", Dir: filepath.Dir(edited), Files: files, Diags: diags, Subset: subset}
	}
	both := []string{other, edited}
	s.publishDiagnostics(result(false, both, check.Diag{File: edited, Message: "first"}, check.Diag{File: other, Message: "other"}))
	s.publishDiagnostics(result(true, []string{edited}))
	s.publishDiagnostics(result(false, both))

	published := out.publications(t)
	for file, want := range map[string][]int{edited: {1, 0, 0}, other: {1, 0}} {
		var got []int
		for _, diags := range published[file][len(before[file]):] {
			got = append(got, len(diags))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: diagnostics per publication = %v, want %v", filepath.Base(file), got, want)
		}
	}
}

// An edit of a file in a large package publishes that file's diagnostics on
// their own, then the package's.
func TestPublishDiagnostics_EditInALargePackagePublishesTheFileFirst(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var big strings.Builder
	big.WriteString("package app\n")
	for i := 0; big.Len() < 128<<10; i++ {
		fmt.Fprintf(&big, "\nfunc f%d(s string) int {\n\tn := len(s)\n\tfor range n {\n\t\tn += %d\n\t}\n\treturn n\n}\n", i, i)
	}
	root := writeModule(t, coldFiles("app", map[string]string{"big.go": big.String(), "small.go": "package app\n"}))
	s, _, out := newPublishingServer(t, root)
	small := filepath.Join(root, "app", "small.go")
	openFromDisk(t, s, small)
	engine := s.workspace().engine
	if _, err := engine.Get(context.Background(), small); err != nil {
		t.Fatalf("Get: %v", err)
	}
	engine.Wait()
	before := len(out.publications(t)[small])

	editDoc(t, s, small, 2, "package app\n\nfunc g() int { return missing }\n")
	engine.Wait()

	got := out.publications(t)[small][before:]
	want := []string{"undefined: missing"}
	if len(got) != 2 || !slices.Equal(got[0], want) || !slices.Equal(got[1], want) {
		t.Errorf("publications of small.go = %q, want the error from the file's check and from the package's", got)
	}
}
