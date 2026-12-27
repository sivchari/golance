package check

import (
	"context"
	"fmt"
	"go/types"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
)

// gatedChecks observes every recheck through the Importer factory, which
// Engine calls exactly once per recheck, and holds the calls a test asks it
// to until that test releases them.
type gatedChecks struct {
	mu    sync.Mutex
	ctxs  []context.Context
	gates map[int]chan struct{}
}

// hold makes the n-th recheck (1-based) block until the returned release
// function is called.
func (g *gatedChecks) hold(n int) (release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates == nil {
		g.gates = make(map[int]chan struct{})
	}
	ch := make(chan struct{})
	g.gates[n] = ch
	return sync.OnceFunc(func() { close(ch) })
}

func (g *gatedChecks) hook(imp Importer) Importer {
	return func(ctx context.Context) types.ImporterFrom {
		g.mu.Lock()
		g.ctxs = append(g.ctxs, ctx)
		gate := g.gates[len(g.ctxs)]
		g.mu.Unlock()
		if gate != nil {
			<-gate
		}
		return imp(ctx)
	}
}

// started returns how many rechecks have reached the importer factory.
func (g *gatedChecks) started() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.ctxs)
}

// ctx returns the context of the n-th recheck (1-based).
func (g *gatedChecks) ctx(n int) context.Context {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ctxs[n-1]
}

// published records every OnResult call in order.
type published struct {
	mu      sync.Mutex
	results []*Result
}

func (p *published) record(r *Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.results = append(p.results, r)
}

func (p *published) all() []*Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*Result(nil), p.results...)
}

// summary renders r as its package path and diagnostic messages.
func summary(r *Result) string {
	msgs := make([]string, 0, len(r.Diags))
	for _, d := range r.Diags {
		msgs = append(msgs, d.Message)
	}
	return r.PkgPath + ": " + strings.Join(msgs, "; ")
}

func summaries(results []*Result) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, summary(r))
	}
	return out
}

// setText opens or replaces path's overlay content.
func setText(ov *overlay.Overlay, path, text string) {
	ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI:        uri.File(path),
		LanguageID: "go",
		Version:    1,
		Text:       text,
	}})
}

// undefinedText is a basic.go whose only diagnostic names version.
func undefinedText(version int) string {
	return fmt.Sprintf("package basic\n\nfunc Add(a, b int) int { return a + b + v%d }\n", version)
}

// wantOnly fails the test unless exactly one result was published and it
// reports version's content.
func wantOnly(t *testing.T, got []*Result, version int) {
	t.Helper()
	want := fmt.Sprintf("v%d", version)
	if len(got) != 1 || len(got[0].Diags) != 1 || !strings.Contains(got[0].Diags[0].Message, want) {
		t.Fatalf("published %q, want exactly one result reporting undefined %s", summaries(got), want)
	}
}

// TestEngine_Invalidate_StartsWithoutDelay asserts that an edit after a
// quiet period is checked without any timer having to elapse: inside a
// synctest bubble time only advances once every goroutine is blocked, and
// synctest.Wait never advances it.
func TestEngine_Invalidate_StartsWithoutDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out published
		e, root := newTestEngine(t, overlay.New(), Options{OnResult: out.record})

		e.Invalidate(filepath.Join(root, "basic"))
		synctest.Wait()

		if got := out.all(); len(got) != 1 {
			t.Fatalf("published %q before any time passed, want one result", summaries(got))
		}
	})
}

// TestEngine_Invalidate_SupersedesRunningCheck asserts that edits arriving
// while a check runs cancel it, start no second check alongside it, and end
// in exactly one trailing check of the final content.
func TestEngine_Invalidate_SupersedesRunningCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		release := gates.hold(1)
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		defer release()
		path := filepath.Join(root, "basic", "basic.go")

		setText(ov, path, undefinedText(1))
		e.Invalidate(filepath.Dir(path))
		synctest.Wait()
		if got := gates.started(); got != 1 {
			t.Fatalf("%d checks started for the first edit, want 1", got)
		}

		for version := 2; version <= 20; version++ {
			setText(ov, path, undefinedText(version))
			e.Invalidate(filepath.Dir(path))
		}
		synctest.Wait()
		if err := gates.ctx(1).Err(); err == nil {
			t.Error("the running check's context is still live after a newer edit")
		}
		if got := gates.started(); got != 1 {
			t.Errorf("%d checks started while the first still ran, want 1", got)
		}

		release()
		synctest.Wait()

		if got := gates.started(); got != 2 {
			t.Errorf("%d checks ran for a burst of edits, want 2 (the superseded one and one trailing)", got)
		}
		wantOnly(t, out.all(), 20)
	})
}

// TestEngine_Invalidate_UndoStillPublishes covers an edit undone while the
// check of the original content still runs: that check's content is current
// again, and the content must still end up published once.
func TestEngine_Invalidate_UndoStillPublishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		release := gates.hold(1)
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		defer release()
		path := filepath.Join(root, "basic", "basic.go")

		for _, version := range []int{1, 2, 1} {
			setText(ov, path, undefinedText(version))
			e.Invalidate(filepath.Dir(path))
			synctest.Wait()
		}
		release()
		synctest.Wait()

		wantOnly(t, out.all(), 1)
	})
}

// TestEngine_Invalidate_JoinsRunningRequestCheck asserts that a background
// check of content a request is already checking reuses that check instead
// of running a second one.
func TestEngine_Invalidate_JoinsRunningRequestCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		release := gates.hold(1)
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		defer release()
		path := filepath.Join(root, "basic", "basic.go")
		setText(ov, path, undefinedText(1))

		done := make(chan error, 1)
		e.Invalidate(filepath.Dir(path))
		go func() {
			_, err := e.Get(context.Background(), path)
			done <- err
		}()
		synctest.Wait()
		release()
		synctest.Wait()

		if err := <-done; err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got := gates.started(); got != 1 {
			t.Errorf("%d checks ran, want 1 shared by the request and the background recheck", got)
		}
		wantOnly(t, out.all(), 1)
	})
}

// TestEngine_Get_NeverPublishesStaleOpenContent asserts that a check whose
// open document has changed since it was read publishes nothing: its
// positions no longer describe the editor's buffer.
func TestEngine_Get_NeverPublishesStaleOpenContent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		release := gates.hold(1)
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		defer release()
		path := filepath.Join(root, "basic", "basic.go")
		setText(ov, path, undefinedText(1))

		done := make(chan error, 1)
		go func() {
			_, err := e.Get(context.Background(), path)
			done <- err
		}()
		synctest.Wait()
		setText(ov, path, undefinedText(2))
		release()

		if err := <-done; err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got := out.all(); len(got) != 0 {
			t.Errorf("published %q for content the editor had already replaced, want nothing", summaries(got))
		}
	})
}

// countingImports wraps an Importer factory, counting the imports that reach
// the importer it produces and running before on each.
func countingImports(count *int, mu *sync.Mutex, before func(n int)) func(Importer) Importer {
	return func(imp Importer) Importer {
		return func(ctx context.Context) types.ImporterFrom {
			return importerFunc(func(path string) (*types.Package, error) {
				mu.Lock()
				*count++
				n := *count
				mu.Unlock()
				before(n)
				return imp(ctx).ImportFrom(path, "", 0)
			})
		}
	}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func (f importerFunc) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return f(path)
}

// TestEngine_Invalidate_SupersededCheckStopsImporting asserts that a
// superseded check resolves no further imports, which is where most of a
// check's time goes, so the trailing check starts promptly.
func TestEngine_Invalidate_SupersededCheckStopsImporting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var imports int
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, countingImports(&imports, &mu, func(n int) {
			if n == 1 {
				<-gate
			}
		}))
		defer release()
		path := filepath.Join(root, "basic", "basic.go")

		setText(ov, path, "package basic\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nvar _ = fmt.Sprint(strings.ToUpper(\"a\"))\n")
		e.Invalidate(filepath.Dir(path))
		synctest.Wait()

		setText(ov, path, undefinedText(2))
		e.Invalidate(filepath.Dir(path))
		synctest.Wait()
		release()
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		if imports != 1 {
			t.Errorf("%d imports resolved, want 1: the superseded check must not go on to its second import", imports)
		}
		wantOnly(t, out.all(), 2)
	})
}

// TestEngine_InvalidateDependency_RunsAfterEditedUnit asserts that the
// rechecks of packages affected by a dependency change neither run alongside
// nor publish before the check of the edited package.
func TestEngine_InvalidateDependency_RunsAfterEditedUnit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		edited := filepath.Join(root, "basic", "basic.go")
		dependent := filepath.Join(root, "overlaypkg", "overlaypkg.go")
		for _, path := range []string{edited, dependent} {
			if _, err := e.Get(context.Background(), path); err != nil {
				t.Fatalf("Get(%s): %v", path, err)
			}
		}
		warm := len(out.all())

		release := gates.hold(3)
		defer release()
		setText(ov, edited, undefinedText(1))
		e.Invalidate(filepath.Dir(edited))
		e.InvalidateDependency([]string{filepath.Dir(dependent)})
		synctest.Wait()
		if got := gates.started(); got != 3 {
			t.Errorf("%d checks started while the edited package was still being checked, want 3 (two warm-ups and the edited one)", got)
		}
		if got := out.all()[warm:]; len(got) != 0 {
			t.Errorf("published %q before the edited package's result", summaries(got))
		}

		release()
		synctest.Wait()
		time.Sleep(dependencyQuiet)
		synctest.Wait()

		got := out.all()[warm:]
		if len(got) != 2 || got[0].Dir != filepath.Dir(edited) || got[1].Dir != filepath.Dir(dependent) {
			t.Fatalf("published %q, want the edited package then its dependent", summaries(got))
		}
	})
}

// TestEngine_InvalidateDependency_WaitsForEditingToPause asserts that a
// dependency recheck does not start between two edits that follow each other
// closely, and starts once no other follows.
func TestEngine_InvalidateDependency_WaitsForEditingToPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		edited := filepath.Join(root, "basic", "basic.go")
		dependent := filepath.Join(root, "overlaypkg", "overlaypkg.go")
		for _, path := range []string{edited, dependent} {
			if _, err := e.Get(context.Background(), path); err != nil {
				t.Fatalf("Get(%s): %v", path, err)
			}
		}
		warm := len(out.all())

		for i := 1; i <= 3; i++ {
			setText(ov, edited, undefinedText(i))
			e.Invalidate(filepath.Dir(edited))
			e.InvalidateDependency([]string{filepath.Dir(dependent)})
			time.Sleep(dependencyQuiet / 2)
			synctest.Wait()
		}
		for _, r := range out.all()[warm:] {
			if r.Dir == filepath.Dir(dependent) {
				t.Fatalf("published %q, want no dependent while edits follow each other", summaries(out.all()[warm:]))
			}
		}

		time.Sleep(dependencyQuiet)
		synctest.Wait()

		got := out.all()[warm:]
		if len(got) != 4 || got[3].Dir != filepath.Dir(dependent) {
			t.Fatalf("published %q, want the edited package three times then its dependent", summaries(got))
		}
	})
}

// TestEngine_InvalidateDependency_DropsOvertakenResult asserts that a check
// which a dependency change overtook does not publish, even when a waiting
// request keeps it running: what it resolved may no longer hold, as when it
// started before imports could be resolved at all.
func TestEngine_InvalidateDependency_DropsOvertakenResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		releaseOld, releaseNew := gates.hold(1), gates.hold(2)
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		defer releaseOld()
		defer releaseNew()
		path := filepath.Join(root, "basic", "basic.go")
		setText(ov, path, undefinedText(1))

		done := make(chan error, 1)
		go func() {
			_, err := e.Get(context.Background(), path)
			done <- err
		}()
		synctest.Wait()
		e.InvalidateDependency([]string{filepath.Dir(path)})
		synctest.Wait()

		releaseOld()
		synctest.Wait()
		if got := out.all(); len(got) != 0 {
			t.Errorf("the overtaken check published %q, want nothing before its replacement", summaries(got))
		}

		releaseNew()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Get: %v", err)
		}
		wantOnly(t, out.all(), 1)
	})
}

// TestEngine_InvalidateDependency_EditPromotesWaitingUnit asserts that a
// package waiting for its turn as a dependent is checked at once when it is
// edited itself.
func TestEngine_InvalidateDependency_EditPromotesWaitingUnit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		var out published
		ov := overlay.New()
		e, root := newTestEngineWithImporterHook(t, ov, Options{OnResult: out.record}, gates.hook)
		slow := filepath.Join(root, "basic", "basic.go")
		other := filepath.Join(root, "overlaypkg", "overlaypkg.go")
		for _, path := range []string{slow, other} {
			if _, err := e.Get(context.Background(), path); err != nil {
				t.Fatalf("Get(%s): %v", path, err)
			}
		}
		warm := len(out.all())

		release := gates.hold(3)
		defer release()
		setText(ov, slow, undefinedText(1))
		e.Invalidate(filepath.Dir(slow))
		synctest.Wait()
		e.InvalidateDependency([]string{filepath.Dir(other)})
		synctest.Wait()
		e.Invalidate(filepath.Dir(other))
		synctest.Wait()

		if got := out.all()[warm:]; len(got) != 1 || got[0].Dir != filepath.Dir(other) {
			t.Errorf("published %q, want the newly edited package without waiting for the slow one", summaries(got))
		}
	})
}
