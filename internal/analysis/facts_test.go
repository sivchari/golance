package analysis

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// factModule is a module whose findings in the root package depend on facts
// about packages one and two imports away.
func factModule() map[string]string {
	return map[string]string{
		"base/base.go": "package base\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\n" +
			"func Logf(format string, args ...any) { fmt.Printf(format, args...) }\n\n" +
			"func Die() { os.Exit(1) }\n\n" +
			"// Old does nothing.\n//\n// Deprecated: use New.\nfunc Old() {}\n\n" +
			"type T struct{}\n\nfunc (T) Errorf(format string, args ...any) { Logf(format, args...) }\n",
		"mid/mid.go": "package mid\n\nimport \"" + fixtureModule + "/base\"\n\n" +
			"func Logf(format string, args ...any) { base.Logf(format, args...) }\n\n" +
			"func Die() { base.Die() }\n\ntype T = base.T\n\nvar Old = base.Old\n",
		"a.go": "package m\n\nimport (\n\t\"context\"\n\n\t\"" + fixtureModule + "/base\"\n\t\"" + fixtureModule + "/mid\"\n)\n\n" +
			"func F(b bool) {\n\tmid.Logf(\"%d\", \"x\")\n\tmid.T{}.Errorf(\"%d\", \"y\")\n\tbase.Old()\n\n" +
			"\tctx, cancel := context.WithCancel(context.Background())\n\t_ = ctx\n\tif b {\n\t\tmid.Die()\n\t}\n\tcancel()\n}\n",
	}
}

var factAnalyzers = []string{"printf", "lostcancel", "deprecated"}

func factModuleDiagnostics() []string {
	return []string{
		"11: mid.Logf format %d has arg",
		"12: (" + fixtureModule + "/base.T).Errorf format %d has arg",
		"13: base.Old is deprecated: use New.",
	}
}

// countingStore counts the blobs written to the store it wraps.
type countingStore struct {
	*store.CAS
	puts atomic.Int64
}

func (s *countingStore) Put(key uint64, blob []byte) error {
	s.puts.Add(1)
	return s.CAS.Put(key, blob)
}

func newCountingStore(t *testing.T) *countingStore {
	t.Helper()
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	return &countingStore{CAS: cas}
}

func TestAnalyze_FactsAcrossPackages(t *testing.T) {
	t.Parallel()
	f := newFixture(t, factModule())
	diags := analyze(t, newTestDriver(t, f), f.check(""), factAnalyzers...)
	assertDiagnostics(t, diags, factModuleDiagnostics())
}

func TestAnalyze_FactsIndependentOfAnalysisOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t, factModule())
	d := newTestDriver(t, f)
	// Analyzing the dependencies first must not change anything.
	analyze(t, d, f.check("base"), factAnalyzers...)
	analyze(t, d, f.check("mid"), factAnalyzers...)
	after := describe(analyze(t, d, f.check(""), factAnalyzers...))
	fresh := describe(analyze(t, newTestDriver(t, f), f.check(""), factAnalyzers...))
	if !slices.Equal(after, fresh) {
		t.Errorf("after analyzing dependencies: %q\non a fresh driver: %q", after, fresh)
	}
}

func TestAnalyze_FactsFollowDependencyEdits(t *testing.T) {
	t.Parallel()
	f := newFixture(t, factModule())
	d := newTestDriver(t, f)
	assertDiagnostics(t, analyze(t, d, f.check(""), "printf"), factModuleDiagnostics()[:2])

	// base.Logf stops being a printf wrapper, two imports away from a.go.
	writeFixtureFile(t, f.root, "base/base.go", "package base\n\nimport \"os\"\n\n"+
		"func Logf(format string, args ...any) {}\n\nfunc Die() { os.Exit(1) }\n\n"+
		"func Old() {}\n\ntype T struct{}\n\nfunc (T) Errorf(format string, args ...any) {}\n")
	if diags := analyze(t, d, f.check(""), "printf"); len(diags) != 0 {
		t.Errorf("after the dependency changed: %q, want none", describe(diags))
	}
}

func TestAnalyze_FactsPersist(t *testing.T) {
	t.Parallel()
	f := newFixture(t, factModule())
	cas := newCountingStore(t)

	first := analyze(t, newTestDriver(t, f, WithStore(cas)), f.check(""), factAnalyzers...)
	stored := cas.puts.Load()
	if stored == 0 {
		t.Fatal("no facts were persisted")
	}

	second := analyze(t, newTestDriver(t, f, WithStore(cas)), f.check(""), factAnalyzers...)
	if n := cas.puts.Load() - stored; n != 0 {
		t.Errorf("a second driver computed %d fact sets again", n)
	}
	if !slices.Equal(describe(first), describe(second)) {
		t.Errorf("from the store: %q, computed: %q", describe(second), describe(first))
	}
}

func TestAnalyze_FactsUnavailableWithoutDependencies(t *testing.T) {
	t.Parallel()
	f := newFixture(t, factModule())
	d, err := NewDriver()
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	// Only fmt's hard-coded knowledge is left, which covers none of these.
	if diags := analyze(t, d, f.check(""), "printf"); len(diags) != 0 {
		t.Errorf("got %q, want none", describe(diags))
	}
}

func TestAnalyze_CanceledDuringFacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t, factModule())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newTestDriver(t, f).Analyze(ctx, f.check(""), lookupAnalyzers(t, "printf"))
	if err == nil {
		t.Fatal("Analyze with a canceled context returned no error")
	}
}
