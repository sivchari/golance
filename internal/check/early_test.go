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
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

const (
	earlyA     = "package p\n\nfunc A() int { return 1 }\n"
	earlyB     = "package p\n\nfunc B() int {\n\tvar s string = A()\n\treturn len(s)\n}\n"
	earlyTest  = "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tvar s string = 1\n\t_ = s\n}\n"
	earlyAName = "a.go"
	earlyBName = "b.go"
	earlyTName = "a_test.go"
)

// resultLog records the results an Engine published.
type resultLog struct {
	mu      sync.Mutex
	results []*Result
	added   chan struct{} // holds a value once a result was added
}

func (p *resultLog) add(r *Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.results = append(p.results, r)
	select {
	case p.added <- struct{}{}:
	default:
	}
}

func (p *resultLog) take() []*Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.results
	p.results = nil
	return out
}

// newEarlyEngine writes a one-package module, opens a.go, b.go and a_test.go
// and checks the package once.
func newEarlyEngine(t *testing.T, opts Options) (*Engine, *overlay.Overlay, *resultLog, string) {
	t.Helper()
	root := t.TempDir()
	for name, text := range map[string]string{
		"go.mod":   "module example.com/p\n\ngo 1.26\n",
		earlyAName: earlyA,
		earlyBName: earlyB,
		earlyTName: earlyTest,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	ov := overlay.New()
	out := &resultLog{added: make(chan struct{}, 1)}
	opts.OnResult = out.add
	cache := typecheck.NewCache()
	e := New(NewGraphSource(snap, ov), ov, func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(token.NewFileSet(), nil, stubExports{}, cache)
	}, opts)
	t.Cleanup(func() {
		e.Stop()
		e.Wait()
	})
	for name, text := range map[string]string{earlyAName: earlyA, earlyBName: earlyB, earlyTName: earlyTest} {
		openText(ov, filepath.Join(root, name), text)
	}
	if _, err := e.Get(context.Background(), filepath.Join(root, earlyAName)); err != nil {
		t.Fatalf("Get: %v", err)
	}
	e.Wait()
	out.take()
	return e, ov, out, root
}

// stubExports has no export data: the fixture imports only "testing", whose
// absence the checks under test report alike.
type stubExports struct{}

func (stubExports) ExportData(string) ([]byte, bool, error) { return nil, false, nil }

func openText(ov *overlay.Overlay, path, text string) {
	ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: text}})
}

// describe renders results as one line each: the files they speak for and the
// files and lines of their diagnostics.
func describe(results []*Result) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		files := make([]string, 0, len(r.Files))
		for _, f := range r.Files {
			files = append(files, filepath.Base(f))
		}
		slices.Sort(files)
		var diags []string
		for _, d := range r.Diags {
			if !strings.Contains(d.Message, "testing") {
				diags = append(diags, filepath.Base(d.File)+":"+d.Message)
			}
		}
		slices.Sort(diags)
		kind := "full"
		if r.Subset {
			kind = "subset"
		}
		out = append(out, kind+" "+strings.Join(files, ",")+" ["+strings.Join(diags, "; ")+"]")
	}
	return out
}

// TestEngine_Invalidate_PublishesEditedFilesFirst asserts that the
// diagnostics of an edited file are published, as those of the full check,
// before the check of the whole unit completes, and that they speak for no
// other file.
func TestEngine_Invalidate_PublishesEditedFilesFirst(t *testing.T) {
	const (
		otherErrors = "a_test.go:cannot use 1 (untyped int constant) as string value in variable declaration; "
		callerError = "b.go:cannot use A() (value of type int) as string value in variable declaration"
	)
	tests := []struct {
		name string
		opts Options
		file string
		text string
		want []string
	}{
		{
			name: "error in an edited body",
			opts: Options{Limits: &Limits{EarlyBytes: 1}},
			file: earlyAName,
			text: "package p\n\nfunc A() int { return x }\n",
			want: []string{
				"subset a.go [a.go:undefined: x]",
				"full a.go,a_test.go,b.go [a.go:undefined: x; " + otherErrors + callerError + "]",
			},
		},
		{
			name: "changed declaration",
			opts: Options{Limits: &Limits{EarlyBytes: 1}},
			file: earlyAName,
			text: "package p\n\nfunc A() string { return \"\" }\n",
			want: []string{
				"subset a.go []",
				"full a.go,a_test.go,b.go [" + strings.TrimSuffix(otherErrors, "; ") + "]",
			},
		},
		{
			name: "edited test file",
			opts: Options{Limits: &Limits{EarlyBytes: 1}},
			file: earlyTName,
			text: "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = A() }\n",
			want: []string{
				"subset a_test.go []",
				"full a.go,a_test.go,b.go [" + callerError + "]",
			},
		},
		{
			name: "broken package clause",
			opts: Options{Limits: &Limits{EarlyBytes: 1}},
			file: earlyBName,
			text: "pack p\n",
			want: []string{
				"subset b.go [b.go:expected 'package', found pack]",
				"full a.go,a_test.go,b.go [" + otherErrors + "b.go:expected 'package', found pack]",
			},
		},
		{
			name: "unit too small to be worth two checks",
			file: earlyAName,
			text: "package p\n\nfunc A() string { return \"\" }\n",
			want: []string{"full a.go,a_test.go,b.go [" + strings.TrimSuffix(otherErrors, "; ") + "]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ov, out, root := newEarlyEngine(t, tt.opts)

			openText(ov, filepath.Join(root, tt.file), tt.text)
			e.Invalidate(root)
			e.Wait()

			if got := describe(out.take()); !slices.Equal(got, tt.want) {
				t.Errorf("published:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// TestEngine_Invalidate_RevertRepublishesTheEditedFile asserts that undoing an
// edit while the unit's check of it is still running publishes the edited file
// again, although the unit's content is once more what was last checked.
func TestEngine_Invalidate_RevertRepublishesTheEditedFile(t *testing.T) {
	gate := make(chan struct{})
	held := make(chan struct{})
	var checks atomic.Int64
	// The second importer is the edited files' check, the third the unit's.
	e, ov, out, root := newEarlyEngine(t, Options{Limits: &Limits{EarlyBytes: 1}})
	imp := e.newImporter
	checks.Store(1)
	e.newImporter = func(ctx context.Context) types.ImporterFrom {
		if checks.Add(1) == 3 {
			close(held)
			<-gate
		}
		return imp(ctx)
	}
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	path := filepath.Join(root, earlyAName)

	openText(ov, path, "package p\n\nfunc A() int { return x }\n")
	e.Invalidate(root)
	<-held
	openText(ov, path, earlyA)
	e.Invalidate(root)
	// Before the held check is let go: once it commits, the reverted content's
	// check is at hand and the whole unit may be published without this.
	out.waitFor(t, "subset a.go []")
	release()
	e.Wait()

	got := describe(out.take())
	if len(got) < 3 || got[0] != "subset a.go [a.go:undefined: x]" || got[1] != "subset a.go []" {
		t.Errorf("published:\n%s\nwant the broken a.go, then the reverted a.go, then the unit", strings.Join(got, "\n"))
	}
}

// TestEngine_Invalidate_EditedFileDoesNotWaitForASupersededCheck asserts that
// an edit's own file is published while the check of an earlier content, which
// cannot be interrupted, is still running.
func TestEngine_Invalidate_EditedFileDoesNotWaitForASupersededCheck(t *testing.T) {
	gate := make(chan struct{})
	held := make(chan struct{})
	var checks atomic.Int64
	e, ov, out, root := newEarlyEngine(t, Options{Limits: &Limits{EarlyBytes: 1}})
	imp := e.newImporter
	checks.Store(1)
	e.newImporter = func(ctx context.Context) types.ImporterFrom {
		if checks.Add(1) == 3 {
			close(held)
			<-gate
		}
		return imp(ctx)
	}
	defer func() {
		close(gate)
		e.Wait()
	}()
	path := filepath.Join(root, earlyAName)
	edit := func(name string) {
		openText(ov, path, "package p\n\nfunc A() int { return "+name+" }\n")
		e.Invalidate(root)
	}

	edit("x")
	<-held
	for _, name := range []string{"y", "z"} {
		edit(name)
		out.waitFor(t, "subset a.go [a.go:undefined: "+name+"]")
	}
}

// waitFor blocks until a result described as want has been published.
func (p *resultLog) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		p.mu.Lock()
		found := slices.Contains(describe(p.results), want)
		p.mu.Unlock()
		if found {
			return
		}
		select {
		case <-p.added:
		case <-deadline:
			t.Fatalf("not published: %s", want)
		}
	}
}
