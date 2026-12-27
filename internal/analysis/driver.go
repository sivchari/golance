package analysis

import (
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"go/types"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"weak"

	goanalysis "golang.org/x/tools/go/analysis"
)

// Package is one type-checked package to analyze.
type Package struct {
	Path  string
	Dir   string
	Fset  *token.FileSet
	Files []*ast.File
	// Types must report the module's Go version from GoVersion: analyzers
	// leave out what depends on a version they cannot see.
	Types *types.Package
	Info  *types.Info
	// TypeErrors are the errors the check reported.
	TypeErrors []types.Error
	// Broken marks a package with parse or type errors, on which only
	// analyzers that tolerate them run.
	Broken bool
	// ReadFile returns the content the package was checked against.
	ReadFile func(filename string) ([]byte, error)
}

// Dependencies resolves the packages an analyzed package imports.
type Dependencies interface {
	// Package returns pkgPath's directory, non-test Go files and direct
	// imports.
	Package(pkgPath string) (dir string, goFiles, imports []string, ok bool)
	// Importer returns an importer whose objects are positioned in fset.
	Importer(fset *token.FileSet) types.ImporterFrom
}

// BlobStore persists dependency facts across processes.
type BlobStore interface {
	Get(ctx context.Context, key uint64) (blob []byte, ok bool, err error)
	Put(key uint64, blob []byte) error
}

// Driver runs analyzers over packages. It is safe for concurrent use.
type Driver struct {
	deps          Dependencies
	store         BlobStore
	logger        *slog.Logger
	readFile      func(string) ([]byte, error)
	sizes         types.Sizes
	immutableDirs []string
	// factWorkers bounds the dependencies analyzed at once.
	factWorkers int
	// stdlib is the source tree of the standard library under analysis.
	stdlib       string
	buildContext string

	modules modules

	mu sync.Mutex
	// disabled holds, per package path, the analyzers that panicked on it, each
	// with the check of the package it panicked on.
	disabled map[string]map[*goanalysis.Analyzer]weak.Pointer[types.Package]
	// facts is the latest fact set computed for each dependency.
	facts map[string]depFacts
}

// Option configures a Driver.
type Option func(*Driver)

// WithDependencies lets analyzers see facts about imported packages. Without
// it they only know the facts of the package under analysis.
func WithDependencies(deps Dependencies) Option {
	return func(d *Driver) { d.deps = deps }
}

// WithStore persists dependency facts in store.
func WithStore(store BlobStore) Option {
	return func(d *Driver) { d.store = store }
}

// WithLogger sets where analyzer failures are reported.
func WithLogger(logger *slog.Logger) Option {
	return func(d *Driver) { d.logger = logger }
}

// WithDependencySource sets how dependency sources are read, so that unsaved
// edits are seen.
func WithDependencySource(readFile func(string) ([]byte, error)) Option {
	return func(d *Driver) { d.readFile = readFile }
}

// WithImmutableDirs names trees, such as the module cache, whose files never
// change once written, so their facts are keyed by directory alone. The
// standard library is always one of them.
func WithImmutableDirs(dirs ...string) Option {
	return func(d *Driver) { d.immutableDirs = dirs }
}

// WithGOROOT names the GOROOT the analyzed code is built with, which spares
// asking the go command for it. "" changes nothing.
func WithGOROOT(dir string) Option {
	return func(d *Driver) {
		if dir != "" {
			d.stdlib = filepath.Join(dir, "src")
		}
	}
}

// WithBuildContext names the build configuration facts are computed under.
func WithBuildContext(fingerprint string) Option {
	return func(d *Driver) { d.buildContext = fingerprint }
}

// WithArch sizes types as on goarch rather than on the architecture this
// binary was built for. An architecture go/types does not know changes
// nothing.
func WithArch(goarch string) Option {
	return func(d *Driver) {
		if sizes := types.SizesFor("gc", goarch); sizes != nil {
			d.sizes = sizes
		}
	}
}

// WithFactWorkers sets how many dependencies' facts are computed at once. The
// default is a quarter of the processors, so requests are never starved and
// few packages' syntax and types are held at a time.
func WithFactWorkers(n int) Option {
	return func(d *Driver) { d.factWorkers = n }
}

// maxFactWorkers bounds the default number of fact workers: each holds the
// syntax and types of one package.
const maxFactWorkers = 4

// NewDriver returns a Driver.
func NewDriver(opts ...Option) (*Driver, error) {
	sizes := types.SizesFor("gc", build.Default.GOARCH)
	if sizes == nil {
		return nil, fmt.Errorf("analysis: unknown architecture %q", build.Default.GOARCH)
	}
	d := &Driver{
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		readFile:    os.ReadFile,
		sizes:       sizes,
		factWorkers: max(1, min(maxFactWorkers, runtime.GOMAXPROCS(0)/4)),
		disabled:    make(map[string]map[*goanalysis.Analyzer]weak.Pointer[types.Package]),
		facts:       make(map[string]depFacts),
	}
	for _, opt := range opts {
		opt(d)
	}
	if d.stdlib == "" {
		d.stdlib = filepath.Join(goroot(), "src")
	}
	d.immutableDirs = append(d.immutableDirs, d.stdlib)
	registerFactTypes()
	return d, nil
}

var registerFactTypes = sync.OnceFunc(func() {
	for _, a := range Analyzers() {
		for _, pass := range requireOrder([]*goanalysis.Analyzer{a.Pass}) {
			for _, f := range pass.FactTypes {
				gob.Register(f)
			}
		}
	}
})

// requireOrder returns passes and everything they require, each after its
// requirements.
func requireOrder(passes []*goanalysis.Analyzer) []*goanalysis.Analyzer {
	var out []*goanalysis.Analyzer
	seen := make(map[*goanalysis.Analyzer]bool)
	var visit func(*goanalysis.Analyzer)
	visit = func(a *goanalysis.Analyzer) {
		if seen[a] {
			return
		}
		seen[a] = true
		for _, r := range a.Requires {
			visit(r)
		}
		out = append(out, a)
	}
	for _, a := range passes {
		visit(a)
	}
	return out
}

// Analyze runs analyzers over pkg and returns their findings in position
// order. It returns ctx's error if canceled before finishing.
func (d *Driver) Analyze(ctx context.Context, pkg *Package, analyzers []*Analyzer) ([]Diagnostic, error) {
	return d.AnalyzeStaged(ctx, pkg, analyzers, nil)
}

// AnalyzeStaged is Analyze for a caller that can use some findings early:
// when facts of dependencies still have to be computed, early is first called
// with the findings of the analyzers that need none, if there are any.
func (d *Driver) AnalyzeStaged(ctx context.Context, pkg *Package, analyzers []*Analyzer, early func([]Diagnostic)) ([]Diagnostic, error) {
	if pkg.Types == nil || pkg.Info == nil {
		return nil, errors.New("analysis: package is not type-checked")
	}
	roots := make(map[*goanalysis.Analyzer]*Analyzer, len(analyzers))
	passes := make([]*goanalysis.Analyzer, 0, len(analyzers))
	for _, a := range analyzers {
		roots[a.Pass] = a
		passes = append(passes, a.Pass)
	}
	order := runnable(requireOrder(passes), pkg.Broken || lacksTypes(pkg))

	var factPasses []*goanalysis.Analyzer
	for _, a := range order {
		if len(a.FactTypes) > 0 {
			factPasses = append(factPasses, a)
		}
	}
	batch, err := d.planFacts(ctx, pkg, factPasses)
	if err != nil {
		return nil, err
	}

	conv := newConverter(pkg)
	var out []Diagnostic
	run := &passRun{
		pkg:    pkg,
		module: d.modules.lookup(pkg.Dir),
		facts:  newPassFacts(pkg.Types, batch.lookupFacts),
		report: func(a *goanalysis.Analyzer, diag *goanalysis.Diagnostic) {
			if root := roots[a]; root != nil {
				if converted, ok := conv.convert(root, diag); ok {
					out = append(out, converted)
				}
			}
		},
	}
	if early != nil && len(batch.missing) > 0 {
		if err := d.run(ctx, run, factless(order)); err != nil {
			return nil, err
		}
		if len(out) > 0 {
			sortDiagnostics(out)
			early(slices.Clone(out))
		}
	}
	if err := batch.compute(ctx, d.factWorkers); err != nil {
		return nil, err
	}
	if err := d.run(ctx, run, order); err != nil {
		return nil, err
	}
	sortDiagnostics(out)
	return out, nil
}

// factless returns the analyzers of order that neither export facts nor
// require one that does.
func factless(order []*goanalysis.Analyzer) []*goanalysis.Analyzer {
	needs := make(map[*goanalysis.Analyzer]bool, len(order))
	var out []*goanalysis.Analyzer
	for _, a := range order {
		needs[a] = len(a.FactTypes) > 0 || slices.ContainsFunc(a.Requires, func(r *goanalysis.Analyzer) bool { return needs[r] })
		if !needs[a] {
			out = append(out, a)
		}
	}
	return out
}

// runnable drops from order the analyzers that cannot run: on a broken
// package, those needing correct types and everything requiring them.
func runnable(order []*goanalysis.Analyzer, broken bool) []*goanalysis.Analyzer {
	if !broken {
		return order
	}
	skipped := make(map[*goanalysis.Analyzer]bool)
	out := make([]*goanalysis.Analyzer, 0, len(order))
	for _, a := range order {
		ok := a.RunDespiteErrors
		for _, r := range a.Requires {
			ok = ok && !skipped[r]
		}
		if !ok {
			skipped[a] = true
			continue
		}
		out = append(out, a)
	}
	return out
}

// passRun is the state shared by the analyzers running over one package.
type passRun struct {
	pkg    *Package
	module goanalysis.Module
	facts  *passFacts
	report func(*goanalysis.Analyzer, *goanalysis.Diagnostic)

	// results and done carry over from one call of run to the next, and
	// tried holds what is not to run again.
	results map[*goanalysis.Analyzer]any
	done    map[*goanalysis.Analyzer]bool
	tried   map[*goanalysis.Analyzer]bool
}

// run applies order to r's package one analyzer at a time, skipping those
// an earlier call ran. An analyzer that fails only takes down those
// requiring it.
func (d *Driver) run(ctx context.Context, r *passRun, order []*goanalysis.Analyzer) error {
	info := withFileVersions(r.pkg.Info, r.pkg.Files, r.module.GoVersion)
	others := otherFiles(r.pkg.Dir)
	if r.tried == nil {
		r.results = make(map[*goanalysis.Analyzer]any, len(order))
		r.done = make(map[*goanalysis.Analyzer]bool, len(order))
		r.tried = make(map[*goanalysis.Analyzer]bool, len(order))
	}

	for _, a := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.tried[a] {
			continue
		}
		resultOf, ok := requiredResults(a, r.results, r.done)
		if !ok || d.isDisabled(r.pkg.Types, a) {
			continue
		}
		r.tried[a] = true
		var diags []goanalysis.Diagnostic
		pass := &goanalysis.Pass{
			Analyzer:          a,
			Fset:              r.pkg.Fset,
			Files:             r.pkg.Files,
			OtherFiles:        others,
			Pkg:               r.pkg.Types,
			TypesInfo:         info,
			TypesSizes:        d.sizes,
			Module:            &r.module,
			ResultOf:          resultOf,
			ReadFile:          r.pkg.ReadFile,
			Report:            func(diag goanalysis.Diagnostic) { diags = append(diags, diag) },
			ImportObjectFact:  r.facts.importObjectFact,
			ImportPackageFact: r.facts.importPackageFact,
			ExportObjectFact:  r.facts.exportObjectFact,
			ExportPackageFact: r.facts.exportPackageFact,
			AllObjectFacts:    func() []goanalysis.ObjectFact { return r.facts.allObjectFacts(a) },
			AllPackageFacts:   func() []goanalysis.PackageFact { return r.facts.allPackageFacts(a) },
		}
		if a.RunDespiteErrors {
			pass.TypeErrors = r.pkg.TypeErrors
		}
		result, err := d.apply(pass)
		if err != nil {
			d.logger.Debug("analysis: analyzer failed", "analyzer", a.Name, "package", r.pkg.Path, "err", err)
			continue
		}
		r.results[a], r.done[a] = result, true
		for i := range diags {
			r.report(a, &diags[i])
		}
	}
	return nil
}

func requiredResults(a *goanalysis.Analyzer, results map[*goanalysis.Analyzer]any, done map[*goanalysis.Analyzer]bool) (map[*goanalysis.Analyzer]any, bool) {
	out := make(map[*goanalysis.Analyzer]any, len(a.Requires))
	for _, r := range a.Requires {
		if !done[r] {
			return nil, false
		}
		out[r] = results[r]
	}
	return out, true
}

// apply runs one pass, turning a panic into an error and disabling the
// analyzer for that check of the package.
func (d *Driver) apply(pass *goanalysis.Pass) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			// A package using cgo panics the same analyzers on every check,
			// so only the first panic is worth a stack in the log.
			level := slog.LevelDebug
			if d.disable(pass.Pkg, pass.Analyzer) {
				level = slog.LevelError
			}
			d.logger.Log(context.Background(), level, "analysis: analyzer panicked, disabled until the package is checked again",
				"analyzer", pass.Analyzer.Name, "package", pass.Pkg.Path(), "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("analysis: %s panicked: %v", pass.Analyzer.Name, p)
		}
	}()
	result, err = pass.Analyzer.Run(pass)
	if err == nil && pass.Analyzer.ResultType != nil && reflect.TypeOf(result) != pass.Analyzer.ResultType {
		err = fmt.Errorf("analysis: %s returned %T, want %s", pass.Analyzer.Name, result, pass.Analyzer.ResultType)
	}
	return result, err
}

func (d *Driver) isDisabled(pkg *types.Package, a *goanalysis.Analyzer) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	checked, ok := d.disabled[pkg.Path()][a]
	return ok && checked.Value() == pkg
}

// disable keeps a from running on pkg again, and reports whether it is the
// first time for pkg's path.
func (d *Driver) disable(pkg *types.Package, a *goanalysis.Analyzer) (first bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	disabled := d.disabled[pkg.Path()]
	if disabled == nil {
		disabled = make(map[*goanalysis.Analyzer]weak.Pointer[types.Package])
		d.disabled[pkg.Path()] = disabled
	}
	_, seen := disabled[a]
	disabled[a] = weak.Make(pkg)
	return !seen
}

// otherFiles returns the non-Go sources of dir, which some analyzers check
// against the Go declarations.
func otherFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		switch filepath.Ext(e.Name()) {
		case ".s", ".S", ".c", ".h", ".cc", ".cpp":
			if !e.IsDir() {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
	}
	return out
}
