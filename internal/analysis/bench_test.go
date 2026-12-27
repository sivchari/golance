package analysis

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"runtime"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// checkListed type-checks the listed package pkgPath from its sources.
func (f *fixture) checkListed(pkgPath string) *Package {
	f.t.Helper()
	listed, ok := f.pkgs[pkgPath]
	if !ok {
		f.t.Fatalf("%s is not listed", pkgPath)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range listed.GoFiles {
		file, err := parser.ParseFile(fset, name, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			f.t.Fatalf("parse: %v", err)
		}
		files = append(files, file)
	}
	pkg, info, errs := typecheck.CheckPackage(fset, files, pkgPath, f.Importer(fset),
		typecheck.WithGoVersion(typecheck.LangVersion(new(ModuleVersions).GoVersion(listed.Dir))))
	if len(errs) > 0 {
		f.t.Fatalf("type errors: %v", errs)
	}
	return &Package{
		Path: pkgPath, Dir: listed.Dir, Fset: fset, Files: files,
		Types: pkg, Info: info, ReadFile: os.ReadFile,
	}
}

func liveHeap() float64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return float64(stats.HeapAlloc)
}

// BenchmarkAnalyze_NetHTTP measures the default analyzers over net/http,
// with dependency facts computed from source (cold) and already held
// (warm). retained-B is the heap a Driver and its findings still hold after
// one analysis.
func BenchmarkAnalyze_NetHTTP(b *testing.B) {
	benchmarkNetHTTP(b, EnabledWithStaticcheck(nil, nil))
}

// BenchmarkAnalyze_NetHTTPStaticcheck is BenchmarkAnalyze_NetHTTP with the
// "staticcheck" setting on, which adds the checks that need staticcheck's
// intermediate representation of every dependency.
func BenchmarkAnalyze_NetHTTPStaticcheck(b *testing.B) {
	on := true
	benchmarkNetHTTP(b, EnabledWithStaticcheck(nil, &on))
}

func benchmarkNetHTTP(b *testing.B, analyzers []*Analyzer) {
	b.Helper()
	f := newFixture(b, map[string]string{"m.go": "package m\n\nimport _ \"net/http\"\n"})
	pkg := f.checkListed("net/http")
	newDriver := func() *Driver {
		d, err := NewDriver(WithDependencies(f))
		if err != nil {
			b.Fatalf("NewDriver: %v", err)
		}
		return d
	}
	run := func(d *Driver) []Diagnostic {
		diags, err := d.Analyze(context.Background(), pkg, analyzers)
		if err != nil {
			b.Fatalf("Analyze: %v", err)
		}
		return diags
	}
	// Export data is the importer's cost, paid by the type-check that
	// precedes any analysis.
	run(newDriver())

	b.Run("cold", func(b *testing.B) {
		before := liveHeap()
		d := newDriver()
		diags := run(d)
		retained := liveHeap() - before
		runtime.KeepAlive(d)
		b.ReportAllocs()
		for b.Loop() {
			run(newDriver())
		}
		b.ReportMetric(retained, "retained-B")
		b.ReportMetric(float64(len(diags)), "findings")
	})
	b.Run("warm", func(b *testing.B) {
		d := newDriver()
		run(d)
		before := liveHeap()
		diags := run(d)
		retained := liveHeap() - before
		runtime.KeepAlive(diags)
		b.ReportAllocs()
		for b.Loop() {
			run(d)
		}
		b.ReportMetric(retained, "retained-B")
		b.ReportMetric(float64(len(diags)), "findings")
	})
}
