package check

import (
	"context"
	"go/types"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// gatedImporter holds the first import of path until release is closed.
type gatedImporter struct {
	*typecheck.Importer
	path    string
	held    *atomic.Bool
	release <-chan struct{}
}

func (g gatedImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if path == g.path && g.held.CompareAndSwap(false, true) {
		<-g.release
	}
	return g.Importer.ImportFrom(path, dir, mode)
}

func (g gatedImporter) Import(path string) (*types.Package, error) {
	return g.ImportFrom(path, "", 0)
}

// TestEngine_ExternalTest_EditDuringCheck asserts that editing an in-package
// test file while the external test is being checked leaves the diagnostics
// of the edited content, though the external test's own files did not change.
func TestEngine_ExternalTest_EditDuringCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ov := overlay.New()
		var last atomic.Pointer[Result]
		e, root := newFixtureEngine(t, map[string]string{
			"go.mod": "module example.com/x\n\ngo 1.26\n",
			// Only the check of p from source imports strings, so holding
			// that import holds a check of the external test that has read
			// p's test files.
			"p/p.go":           "package p\n\nimport \"strings\"\n\nfunc F() string { return strings.ToUpper(\"a\") }\n",
			"p/export_test.go": "package p\n\nvar Hidden = F\n",
			"p/p_test.go":      "package p_test\n\nimport \"example.com/x/p\"\n\nvar _ = p.Hidden\n",
		}, ov, Options{OnResult: func(r *Result) {
			// The other unit of the directory is p itself.
			if r.PkgPath != "example.com/x/p" {
				last.Store(r)
			}
		}})
		test := filepath.Join(root, "p", "p_test.go")
		export := filepath.Join(root, "p", "export_test.go")

		var held atomic.Bool
		release := make(chan struct{})
		inner := e.newImporter
		e.newImporter = func(ctx context.Context) types.ImporterFrom {
			imp, ok := inner(ctx).(*typecheck.Importer)
			if !ok {
				t.Error("fixture importer is not a *typecheck.Importer")
			}
			return gatedImporter{Importer: imp, path: "strings", held: &held, release: release}
		}

		ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
			URI: uri.File(export), Version: 1, Text: "package p\n\nvar Hidden = F\n",
		}})
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, err := e.Get(context.Background(), test); err != nil {
				t.Errorf("Get: %v", err)
			}
		}()
		synctest.Wait()
		if !held.Load() {
			t.Fatal("no check of the external test is being held")
		}

		if err := ov.DidChange(&protocol.DidChangeTextDocumentParams{
			TextDocument: protocol.VersionedTextDocumentIdentifier{
				TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(export)}, Version: 2,
			},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{
				&protocol.TextDocumentContentChangeWholeDocument{Text: "package p\n"},
			},
		}); err != nil {
			t.Fatalf("DidChange: %v", err)
		}
		e.Invalidate(filepath.Dir(export))
		synctest.Wait()
		close(release)
		<-done
		synctest.Wait()

		cp, err := e.Get(context.Background(), test)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		want := []string{"undefined: p.Hidden"}
		if got := diagnosticMessages(Diagnostics(cp, ov)); !slices.Equal(got, want) {
			t.Errorf("Get reports %q, want %q", got, want)
		}
		var published []string
		if r := last.Load(); r != nil {
			published = diagnosticMessages(r.Diags)
		}
		if !slices.Equal(published, want) {
			t.Errorf("last publication reports %q, want %q", published, want)
		}
	})
}

func diagnosticMessages(diags []Diag) []string {
	var out []string
	for _, d := range diags {
		out = append(out, d.Message)
	}
	return out
}
