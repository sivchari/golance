package analysis

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/analysis/passes/printf"
)

type seen struct{}

// AFact implements analysis.Fact.
func (*seen) AFact() {}

// onDependencies returns an analyzer with a fact type, so that it runs over
// every dependency, calling visit on each.
func onDependencies(name string, visit func(path string)) *Analyzer {
	a := funcAnalyzer(name, func(pass *goanalysis.Pass) (any, error) {
		if pass.Pkg.Path() != fixtureModule {
			visit(pass.Pkg.Path())
		}
		return reportDecls(pass)
	})
	a.Pass.FactTypes = []goanalysis.Fact{(*seen)(nil)}
	return a
}

func TestAnalyze_PartialResultsBeforeDependencyFacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"a.go":   "package m\n\nimport _ \"example.com/m/b\"\n\nfunc F() {}\n",
		"b/b.go": "package b\n\nfunc G() {}\n",
	})
	var visited atomic.Int32
	needy := onDependencies("needy", func(string) { visited.Add(1) })
	local := funcAnalyzer("local", reportDecls)
	analyzers := []*Analyzer{needy, local}

	d := newTestDriver(t, f)
	pkg := f.check("")
	var partials [][]string
	collect := func(found []Diagnostic) {
		if n := visited.Load(); n != 0 {
			t.Errorf("partial results arrived after %d dependencies were analyzed, want before", n)
		}
		partials = append(partials, describe(found))
	}
	diags, err := d.AnalyzeStaged(context.Background(), pkg, analyzers, collect)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if len(partials) != 1 || len(partials[0]) != 1 || partials[0][0] != "a.go:5: local: F" {
		t.Errorf("partial results = %q, want the findings of the analyzer that needs no facts", partials)
	}
	assertDiagnostics(t, diags, []string{"5: local: F", "5: needy: F"})

	// With the facts at hand there is nothing to be early about.
	partials = nil
	visited.Store(0)
	if _, err := d.AnalyzeStaged(context.Background(), pkg, analyzers, collect); err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if len(partials) != 0 {
		t.Errorf("partial results with every fact held = %q, want none", partials)
	}
}

func TestAnalyze_DependencyFactsInParallel(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"a.go":   "package m\n\nimport (\n\t_ \"example.com/m/b\"\n\t_ \"example.com/m/c\"\n)\n",
		"b/b.go": "package b\n",
		"c/c.go": "package c\n",
	})
	var arrived sync.WaitGroup
	arrived.Add(2)
	both := make(chan struct{})
	go func() {
		arrived.Wait()
		close(both)
	}()
	barrier := onDependencies("barrier", func(path string) {
		arrived.Done()
		select {
		case <-both:
		case <-time.After(20 * time.Second):
			t.Errorf("%s was analyzed by itself, want both dependencies at once", path)
		}
	})
	d := newTestDriver(t, f, WithFactWorkers(2))
	if _, err := d.Analyze(context.Background(), f.check(""), []*Analyzer{barrier}); err != nil {
		t.Fatalf("Analyze: %v", err)
	}
}

func TestAnalyze_CancellationDuringDependencyFacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"a.go":   "package m\n\nimport (\n\t_ \"example.com/m/b\"\n\t_ \"example.com/m/c\"\n)\n",
		"b/b.go": "package b\n\nimport _ \"example.com/m/d\"\n",
		"c/c.go": "package c\n\nimport _ \"example.com/m/d\"\n",
		"d/d.go": "package d\n",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var visited atomic.Int32
	canceling := onDependencies("canceling", func(string) {
		visited.Add(1)
		cancel()
	})
	d := newTestDriver(t, f, WithFactWorkers(2))
	if _, err := d.Analyze(ctx, f.check(""), []*Analyzer{canceling}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Analyze = %v, want context.Canceled", err)
	}
	if n := visited.Load(); n != 1 {
		t.Errorf("%d dependencies were analyzed, want only the first", n)
	}
}

func TestPassesFor_SourcesDecideAnalyzers(t *testing.T) {
	t.Parallel()
	all := []*goanalysis.Analyzer{printf.Analyzer, deprecatedAnalyzer, inlineAnalyzer, ctrlflow.Analyzer}
	for _, tt := range []struct {
		name, source string
		want         []*goanalysis.Analyzer
	}{
		{"nothing marked", "package p\n", []*goanalysis.Analyzer{ctrlflow.Analyzer}},
		{"variadic", "package p\nfunc F(...any) {}\n", []*goanalysis.Analyzer{printf.Analyzer, ctrlflow.Analyzer}},
		{"deprecated", "// Deprecated: no.\npackage p\n", []*goanalysis.Analyzer{deprecatedAnalyzer, ctrlflow.Analyzer}},
		{"inline", "package p\n//go:fix inline\nfunc F() {}\n", []*goanalysis.Analyzer{inlineAnalyzer, ctrlflow.Analyzer}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := passesFor(all, map[string][]byte{"a.go": []byte(tt.source)})
			for _, a := range all {
				if slices.Contains(got, a) != slices.Contains(tt.want, a) {
					t.Errorf("%s runs = %v, want %v", a.Name, slices.Contains(got, a), slices.Contains(tt.want, a))
				}
			}
			for i, a := range got {
				for _, r := range a.Requires {
					if !slices.Contains(got[:i], r) {
						t.Errorf("%s runs before %s, which it requires", a.Name, r.Name)
					}
				}
			}
		})
	}
}

// WithFactWorkers computes the facts of n dependencies at once, whatever the
// processors.
func WithFactWorkers(n int) Option {
	return func(d *Driver) { d.factWorkers = n }
}
