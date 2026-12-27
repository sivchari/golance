package analysis

import (
	"context"
	"errors"
	"go/ast"
	"log/slog"
	"slices"
	"strings"
	"testing"

	goanalysis "golang.org/x/tools/go/analysis"
)

// funcAnalyzer wraps run as an analyzer reporting at SeverityWarning.
func funcAnalyzer(name string, run func(*goanalysis.Pass) (any, error), requires ...*goanalysis.Analyzer) *Analyzer {
	return &Analyzer{
		Pass:     &goanalysis.Analyzer{Name: name, Doc: name, Run: run, Requires: requires},
		Severity: SeverityWarning,
	}
}

// reportDecls reports every function declaration as "<name>: <func>".
func reportDecls(pass *goanalysis.Pass) (any, error) {
	for _, f := range pass.Files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok {
				pass.ReportRangef(fn.Name, "%s: %s", pass.Analyzer.Name, fn.Name.Name)
			}
		}
	}
	return nil, nil
}

func TestAnalyze_PanicIsolation(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{"a.go": "package m\n\nfunc F() {}\n", "b/b.go": "package b\n\nfunc G() {}\n"})

	runs := 0
	boom := funcAnalyzer("boom", func(*goanalysis.Pass) (any, error) {
		runs++
		panic("boom")
	})
	dependent := funcAnalyzer("dependent", reportDecls, boom.Pass)
	healthy := funcAnalyzer("healthy", reportDecls)
	analyzers := []*Analyzer{boom, dependent, healthy}

	d := newTestDriver(t, f)
	pkg := f.check("")
	for range 2 {
		diags, err := d.Analyze(context.Background(), pkg, analyzers)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		assertDiagnostics(t, diags, []string{"3: healthy: F"})
	}
	if runs != 1 {
		t.Errorf("the panicking analyzer ran %d times on one package, want 1", runs)
	}
	if _, err := d.Analyze(context.Background(), f.check("b"), analyzers); err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if runs != 2 {
		t.Errorf("the panicking analyzer ran %d times after a second package, want 2", runs)
	}
}

// go/types reports no error for the use of a value whose type a dependency
// failed to declare, and leaves it without a type.
func TestAnalyze_BrokenDependency(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"a.go":   "package m\n\nimport \"example.com/m/b\"\n\nfunc F() {\n\tfor _, it := range b.Items() {\n\t\t_ = it.Name\n\t}\n}\n",
		"b/b.go": "package b\n\nimport \"example.com/nowhere/dep\"\n\nfunc Items() []dep.Item { return nil }\n",
	})
	var log strings.Builder
	d := newTestDriver(t, f, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))

	if _, err := d.Analyze(context.Background(), f.check(""), Analyzers()); err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if strings.Contains(log.String(), "panicked") {
		t.Errorf("an analyzer panicked:\n%s", log.String())
	}
}

// cgo is not run, so what comes from C has no type, and a package using it
// keeps the analyzers that need types.
func TestAnalyze_CgoKeepsTypedAnalyzers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{"a.go": "package m\n\nimport \"C\"\n\nvar v = C.x\n\nfunc F() {}\n"})

	diags, err := newTestDriver(t, f).Analyze(context.Background(), f.check(""), []*Analyzer{funcAnalyzer("typed", reportDecls)})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	assertDiagnostics(t, diags, []string{"7: typed: F"})
}

// A panic may be down to the code as it was, so the analyzer gets another
// run once the package has been checked again.
func TestAnalyze_PanickedAnalyzerRunsOnRecheck(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{"a.go": "package m\n\nfunc F() {}\n"})

	panicked := false
	boom := funcAnalyzer("boom", func(pass *goanalysis.Pass) (any, error) {
		if !panicked {
			panicked = true
			panic("boom")
		}
		return reportDecls(pass)
	})
	d := newTestDriver(t, f)
	for _, want := range [][]string{nil, {"3: boom: F"}} {
		diags, err := d.Analyze(context.Background(), f.check(""), []*Analyzer{boom})
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		assertDiagnostics(t, diags, want)
	}
}

func TestAnalyze_CancellationStopsRemainingAnalyzers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{"a.go": "package m\n\nfunc F() {}\n"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ran := false
	first := funcAnalyzer("first", func(*goanalysis.Pass) (any, error) { cancel(); return nil, nil })
	second := funcAnalyzer("second", func(*goanalysis.Pass) (any, error) { ran = true; return nil, nil }, first.Pass)

	diags, err := newTestDriver(t, f).Analyze(ctx, f.check(""), []*Analyzer{first, second})
	if !errors.Is(err, context.Canceled) || diags != nil {
		t.Errorf("Analyze = %v, %v, want no diagnostics and context.Canceled", diags, err)
	}
	if ran {
		t.Error("an analyzer ran after cancellation")
	}
}

func TestAnalyze_OrderedByPosition(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"a.go": "package m\n\nfunc A() {}\n\nfunc B() {}\n",
		"c.go": "package m\n\nfunc C() {}\n",
	})
	diags, err := newTestDriver(t, f).Analyze(context.Background(), f.check(""),
		[]*Analyzer{funcAnalyzer("z", reportDecls), funcAnalyzer("y", reportDecls)})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	want := []string{"a.go:3: y: A", "a.go:3: z: A", "a.go:5: y: B", "a.go:5: z: B", "c.go:3: y: C", "c.go:3: z: C"}
	if got := describe(diags); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAnalyze_DropsUnsafeFixes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{"a.go": "package m\n\nfunc F() {}\n"})
	overlapping := funcAnalyzer("overlapping", func(pass *goanalysis.Pass) (any, error) {
		pos := pass.Files[0].Name.Pos()
		pass.Report(goanalysis.Diagnostic{Pos: pos, Message: "m", SuggestedFixes: []goanalysis.SuggestedFix{
			{Message: "overlap", TextEdits: []goanalysis.TextEdit{{Pos: pos, End: pos + 1}, {Pos: pos, End: pos + 1}}},
			{Message: "no edits"},
			{Message: "good", TextEdits: []goanalysis.TextEdit{{Pos: pos, End: pos + 1, NewText: []byte("n")}}},
		}})
		return nil, nil
	})
	diags, err := newTestDriver(t, f).Analyze(context.Background(), f.check(""), []*Analyzer{overlapping})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if len(diags) != 1 || len(diags[0].Fixes) != 1 || diags[0].Fixes[0].Title != "good" {
		t.Fatalf("got %+v, want one diagnostic with only the good fix", diags)
	}
}

// What fits an int is judged for the architecture being built.
func TestAnalyze_SizesFollowTheArch(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{"a.go": "package m\n\nfunc shift(x int) int { return x << 40 }\n\nvar _ = shift\n"})

	assertDiagnostics(t, analyze(t, newTestDriver(t, f, WithArch("386")), f.check(""), "shift"),
		[]string{"3: x (32 bits) too small for shift of 40"})
	assertDiagnostics(t, analyze(t, newTestDriver(t, f, WithArch("amd64")), f.check(""), "shift"), nil)
}
