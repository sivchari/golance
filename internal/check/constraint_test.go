package check

import (
	"context"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

var constraintFixture = map[string]string{
	"go.mod":          "module example.com/bc\n\ngo 1.23\n",
	"p/common.go":     "package p\n\nfunc Use() string { return Name() }\n",
	"p/name.go":       "//go:build !plan9\n\npackage p\n\nfunc Name() string { return \"other\" }\n",
	"p/name_plan9.go": "package p\n\nfunc Name() string { return planNine() }\n\nfunc planNine() string { return \"plan9\" }\n",
	"p/tagged.go":     "//go:build mytag\n\npackage p\n\nfunc Name() string { return \"tagged\" }\n",
	"p/gen.go":        "//go:build ignore\n\npackage main\n\nfunc main() {}\n",
	"cmd/main.go":     "package main\n\nfunc version() string { return \"1\" }\n\nfunc main() { println(version()) }\n",
	"cmd/gen.go":      "//go:build ignore\n\npackage main\n\nfunc version() string { return \"gen\" }\n\nfunc main() { println(version()) }\n",
	"p/p_test.go":     "package p\n\nimport \"testing\"\n\nfunc TestName(t *testing.T) { _ = Name() }\n",
	"only/a_test.go":  "package only_test\n\nimport \"testing\"\n\nfunc helper() int { return 1 }\n\nfunc TestA(t *testing.T) { _ = helper() }\n",
}

// newFixtureEngine writes files to a fresh module and returns an Engine over
// it with its root.
func newFixtureEngine(t *testing.T, files map[string]string, reader overlay.FileReader, opts Options) (*Engine, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	depFset := token.NewFileSet()
	depCache := typecheck.NewCache()
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depExp := depexport.NewCache(nil, depMeta, depcheck.NewProvider(depMeta, depcheck.Options{}), depexport.Options{})
	imp := Importer(func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(depFset, nil, depExp, depCache)
	})
	e := New(NewGraphSource(snap, reader), reader, imp, opts)
	t.Cleanup(func() { e.Stop(); e.Wait() })
	return e, root
}

func checkedFileNames(cp *CheckedPackage) []string {
	var names []string
	for _, f := range cp.Files() {
		names = append(names, filepath.Base(cp.FileSet().File(f.Pos()).Name()))
	}
	slices.Sort(names)
	return names
}

func errorMessages(cp *CheckedPackage, reader overlay.FileReader) []string {
	var msgs []string
	for _, d := range Diagnostics(cp, reader) {
		msgs = append(msgs, filepath.Base(d.File)+": "+d.Message)
	}
	return msgs
}

func TestEngine_Get_BuildConstraintsExcludeFiles(t *testing.T) {
	ov := overlay.New()
	e, root := newFixtureEngine(t, constraintFixture, ov, Options{})

	cp, err := e.Get(context.Background(), filepath.Join(root, "p", "common.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got, want := checkedFileNames(cp), []string{"common.go", "name.go", "p_test.go"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if msgs := errorMessages(cp, ov); len(msgs) != 0 {
		t.Errorf("diagnostics = %v, want none", msgs)
	}
}

// TestEngine_Invalidate_WhilePublishing_PublishesAgain covers an invalidation
// arriving while the check of the same content is publishing and can still be
// joined: what it published may predate what the invalidation was for, such
// as a file's closing.
func TestEngine_Invalidate_WhilePublishing_PublishesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var count atomic.Int32
		var path string
		e, root := newFixtureEngine(t, constraintFixture, overlay.New(), Options{OnResult: func(r *Result) {
			// The unit of an excluded file: a recheck of one publishes nothing
			// ahead of the unit, which would wait here on a mutex and so not
			// durably.
			if slices.Contains(r.Files, path) && count.Add(1) == 1 {
				<-release
			}
		}})
		path = filepath.Join(root, "p", "name_plan9.go")

		go func() {
			if _, err := e.Get(context.Background(), path); err != nil {
				t.Errorf("Get: %v", err)
			}
		}()
		synctest.Wait() // publishing
		e.Invalidate(filepath.Dir(path))
		synctest.Wait() // the recheck waits for that check
		close(release)
		synctest.Wait()

		if got := count.Load(); got != 2 {
			t.Errorf("published %d times, want 2: once more for the invalidation", got)
		}
	})
}

func TestEngine_Get_ExcludedFileGetsItsOwnUnit(t *testing.T) {
	ov := overlay.New()
	var mu sync.Mutex
	var results []*Result
	e, root := newFixtureEngine(t, constraintFixture, ov, Options{OnResult: func(r *Result) {
		mu.Lock()
		defer mu.Unlock()
		results = append(results, r)
	}})

	for file, want := range map[string][]string{
		// The platform the file name asks for: name.go drops out instead.
		"name_plan9.go": {"common.go", "name_plan9.go", "p_test.go"},
		// A custom tag: name.go's own constraint still admits it, so the
		// unit holds both declarations and the duplicate is not reported.
		"tagged.go": {"common.go", "name.go", "p_test.go", "tagged.go"},
		// No configuration admits "ignore" files alongside others: gen.go
		// is a program of its own.
		"gen.go": {"gen.go"},
		// A command's generator has its main package's clause, and the two
		// mains are never built together.
		"../cmd/gen.go": {"gen.go"},
	} {
		path := filepath.Join(root, "p", file)
		cp, err := e.Get(context.Background(), path)
		if err != nil {
			t.Fatalf("Get(%s): %v", file, err)
		}
		if got := checkedFileNames(cp); !slices.Equal(got, want) {
			t.Errorf("%s: files = %v, want %v", file, got, want)
		}
	}

	// The excluded units publish only for the file they were built for.
	mu.Lock()
	defer mu.Unlock()
	for _, r := range results {
		if len(r.Files) != 1 {
			t.Errorf("result %s files = %v, want just the excluded file", r.PkgPath, r.Files)
		}
		if len(r.Diags) != 0 {
			t.Errorf("result %s diagnostics = %v, want none", r.PkgPath, r.Diags)
		}
	}
}

func TestEngine_Get_UnsavedConstraintEditIsHonored(t *testing.T) {
	ov := overlay.New()
	e, root := newFixtureEngine(t, constraintFixture, ov, Options{})
	path := filepath.Join(root, "p", "name.go")
	ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: uri.File(path), LanguageID: "go", Version: 1,
		Text: "//go:build plan9\n\npackage p\n\nfunc Name() string { return \"other\" }\n",
	}})

	cp, err := e.Get(context.Background(), filepath.Join(root, "p", "common.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := checkedFileNames(cp); slices.Contains(got, "name.go") {
		t.Errorf("files = %v, want name.go excluded by its unsaved constraint", got)
	}
}

func TestEngine_Get_ExternalTestOnlyDirectory(t *testing.T) {
	ov := overlay.New()
	e, root := newFixtureEngine(t, constraintFixture, ov, Options{})

	cp, err := e.Get(context.Background(), filepath.Join(root, "only", "a_test.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if msgs := errorMessages(cp, ov); len(msgs) != 0 {
		t.Errorf("diagnostics = %v, want none", msgs)
	}
	if !strings.Contains(cp.PkgPath(), "only") || cp.Package().Scope().Lookup("helper") == nil {
		t.Errorf("checked %s, want the external test package declaring helper", cp.PkgPath())
	}
}
