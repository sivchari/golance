package server

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/rpc"
)

// Withholding what a missing import causes is for partial results of a cold
// build only: once the index is ready, an import that still fails is published.
func TestPublishDiagnostics_KeepsColdGateImportDiagOnceIndexReady(t *testing.T) {
	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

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
