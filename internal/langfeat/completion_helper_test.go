package langfeat_test

import (
	"context"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// cursorMarker marks the completion position in a fixture source.
const cursorMarker = "<>"

// completionSnapshot loads testdata/completionmod's import graph once for
// every completion test: a `go list` per test case would dominate the run.
var completionSnapshot = sync.OnceValues(func() (*graph.Snapshot, error) {
	root, err := filepath.Abs(filepath.Join("testdata", "completionmod"))
	if err != nil {
		return nil, err
	}
	return graph.Load(graph.Options{Dir: root}, "./...")
})

// completionImporter is shared by every completion test, so that the
// standard library packages the fixtures import are type-checked once.
var completionImporter = sync.OnceValues(func() (check.Importer, error) {
	snap, err := completionSnapshot()
	if err != nil {
		return nil, err
	}
	depFset := token.NewFileSet()
	depCache := typecheck.NewCache()
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depExp := depexport.NewCache(nil, depMeta, depcheck.NewProvider(depMeta, depcheck.Options{}), depexport.Options{})
	return func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(depFset, nil, depExp, depCache)
	}, nil
})

// completionFixture is one checked scratch file with its cursor position.
type completionFixture struct {
	cp     *check.CheckedPackage
	path   string
	text   []byte
	offset int
}

// newCompletionFixture type-checks src as an unsaved file of package sc in
// testdata/completionmod, with the cursor at cursorMarker.
func newCompletionFixture(t testing.TB, src string) completionFixture {
	t.Helper()
	offset := strings.Index(src, cursorMarker)
	if offset < 0 {
		t.Fatalf("source has no %s marker:\n%s", cursorMarker, src)
	}
	src = src[:offset] + src[offset+len(cursorMarker):]

	snap, err := completionSnapshot()
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	root, err := filepath.Abs(filepath.Join("testdata", "completionmod"))
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	path := filepath.Join(root, "sc", "zz_scratch.go")
	reader := overlay.New()
	reader.DidOpen(&protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: src},
	})
	imp, err := completionImporter()
	if err != nil {
		t.Fatalf("importer: %v", err)
	}
	engine := check.New(check.NewGraphSource(snap, reader), reader, imp, check.Options{})
	t.Cleanup(engine.Stop)
	cp, err := engine.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return completionFixture{cp: cp, path: path, text: []byte(src), offset: offset}
}

// complete runs completion at the fixture's cursor.
func (f completionFixture) complete(t testing.TB, opts langfeat.CompletionOptions) *langfeat.CompletionList {
	t.Helper()
	list, err := langfeat.CompletionWithOptions(context.Background(), f.cp, f.text, f.path, f.offset, opts)
	if err != nil {
		t.Fatalf("CompletionWithOptions: %v", err)
	}
	return list
}

// accept applies item of list to the fixture's text, the way an editor
// that was handed list's insert range would, and returns the new text.
func (f completionFixture) accept(list *langfeat.CompletionList, item *langfeat.CompletionItem) string {
	insert := item.InsertText
	if insert == "" {
		insert = item.Label
	}
	edits := append([]langfeat.Edit{{Range: list.Insert, NewText: insert}}, item.AdditionalTextEdits...)
	slices.SortFunc(edits, func(a, b langfeat.Edit) int { return b.Range.StartOffset - a.Range.StartOffset })
	out := string(f.text)
	for _, e := range edits {
		out = out[:e.Range.StartOffset] + e.NewText + out[e.Range.EndOffset:]
	}
	return out
}

func completionLabels(list *langfeat.CompletionList) []string {
	out := make([]string, len(list.Items))
	for i := range list.Items {
		out[i] = list.Items[i].Label
	}
	return out
}

func findItem(list *langfeat.CompletionList, label string) (langfeat.CompletionItem, bool) {
	for i := range list.Items {
		if list.Items[i].Label == label {
			return list.Items[i], true
		}
	}
	return langfeat.CompletionItem{}, false
}

// completionCase is one table entry: the labels a position must and must
// not offer, and the labels expected to lead the list in order.
type completionCase struct {
	name   string
	src    string
	want   []string
	absent []string
	first  []string
	opts   langfeat.CompletionOptions
}

func runCompletionCases(t *testing.T, cases []completionCase) {
	t.Helper()
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			list := newCompletionFixture(t, tc.src).complete(t, tc.opts)
			labels := completionLabels(list)
			shown := labels[:min(len(labels), 40)]
			for _, want := range tc.want {
				if !slices.Contains(labels, want) {
					t.Errorf("missing %q in %q", want, shown)
				}
			}
			for _, absent := range tc.absent {
				if slices.Contains(labels, absent) {
					t.Errorf("unexpected %q in %q", absent, shown)
				}
			}
			if len(tc.first) > 0 {
				if len(labels) < len(tc.first) || !slices.Equal(labels[:len(tc.first)], tc.first) {
					t.Errorf("leading items = %q, want %q", shown, tc.first)
				}
			}
		})
	}
}

// complete returns the plain-text candidates at offset.
func complete(cp *check.CheckedPackage, text []byte, file string, offset int) ([]langfeat.CompletionItem, error) {
	list, err := langfeat.CompletionWithOptions(context.Background(), cp, text, file, offset, langfeat.CompletionOptions{})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}
