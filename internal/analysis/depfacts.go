package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"hash"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/printf"

	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// factsFormat changes whenever the meaning of a stored fact set does.
const factsFormat = "golance-facts-2"

// depFacts is one dependency's fact set and the content key it is valid for.
type depFacts struct {
	key string
	set *factSet
	// complete is false when a transient failure may have cost facts, so the
	// set must be computed again rather than kept.
	complete bool
}

// factNode is one package in the import closure of an analyzed package.
type factNode struct {
	path    string
	dir     string
	goFiles []string
	// key identifies what facts depends on: the package's sources and those
	// of everything it imports.
	key string
	// sourcesRead is false if a source could not be hashed into key.
	sourcesRead bool
	// sources is what was hashed of a mutable package, until it is analyzed.
	sources map[string][]byte
	// deps are the imports, but for those that would close a cycle, which
	// leave the node incomplete.
	deps  []*factNode
	cycle bool
	// facts is set once, when the package's facts are known.
	facts atomic.Pointer[depFacts]

	// waiting counts the deps not yet computed, and dependents are the
	// nodes to tell once this one is.
	waiting    atomic.Int32
	dependents []*factNode
}

// factBatch holds the facts of the packages one analysis depends on. The
// type information of those it computes is shared between them and released
// with it.
type factBatch struct {
	d           *Driver
	passes      []*goanalysis.Analyzer
	fingerprint string
	fset        *token.FileSet
	imp         types.ImporterFrom
	// nodes is only written while the batch is planned.
	nodes map[string]*factNode
	// missing are the nodes whose facts are still to be computed, each after
	// its imports.
	missing []*factNode
}

// planFacts collects the facts that passes export for every package pkg
// imports, directly or not, as far as they are already known.
//
// The result depends only on the sources involved: each set is computed
// from its own package and the sets of its imports, never from whatever
// happened to be analyzed earlier.
func (d *Driver) planFacts(ctx context.Context, pkg *Package, passes []*goanalysis.Analyzer) (*factBatch, error) {
	b := &factBatch{d: d, passes: passes, nodes: make(map[string]*factNode)}
	if d.deps == nil || len(passes) == 0 {
		return b, nil
	}
	b.fingerprint = d.fingerprint(requireOrder(passes))
	b.fset = token.NewFileSet()
	b.imp = d.deps.Importer(b.fset)
	for _, path := range importsOf(pkg.Files) {
		if _, err := b.plan(ctx, path); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// lookupFacts returns the facts of an imported package, nil if unavailable.
func (b *factBatch) lookupFacts(pkgPath string) *factSet {
	n := b.nodes[pkgPath]
	if n == nil {
		n = b.nodes["vendor/"+pkgPath]
	}
	if n == nil {
		return nil
	}
	if f := n.facts.Load(); f != nil {
		return f.set
	}
	return nil
}

// importsOf returns the distinct import paths of files, sorted.
func importsOf(files []*ast.File) []string {
	var out []string
	for _, f := range files {
		for _, spec := range f.Imports {
			if path, err := strconv.Unquote(spec.Path.Value); err == nil {
				out = append(out, path)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// fingerprint identifies everything but sources that a fact set depends on.
func (d *Driver) fingerprint(passes []*goanalysis.Analyzer) string {
	names := make([]string, len(passes))
	for i, a := range passes {
		names[i] = a.Name
	}
	slices.Sort(names)
	parts := []string{
		factsFormat, runtime.Version(), build.Default.GOOS, build.Default.GOARCH,
		d.buildContext, strings.Join(names, ","),
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		parts = append(parts, info.Main.Version)
		for _, m := range info.Deps {
			if m.Path == "golang.org/x/tools" {
				parts = append(parts, m.Version)
			}
		}
	}
	return strings.Join(parts, "\x00")
}

// plan adds pkgPath and its imports to the batch and returns its node, nil
// for a package that has no facts. The only error is ctx's.
func (b *factBatch) plan(ctx context.Context, pkgPath string) (*factNode, error) {
	if n, ok := b.nodes[pkgPath]; ok {
		return n, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pkgPath == "C" || pkgPath == "unsafe" {
		return nil, nil
	}
	n := &factNode{path: pkgPath}
	b.nodes[pkgPath] = n

	dir, goFiles, imports, ok := b.d.deps.Package(pkgPath)
	if !ok {
		n.facts.Store(&depFacts{})
		return n, nil
	}
	n.dir, n.goFiles = dir, goFiles

	h := sha256.New()
	writeHash(h, b.fingerprint, pkgPath, b.d.dependencyModule(dir).GoVersion)
	n.sources, n.sourcesRead = b.hashSources(h, dir, goFiles)
	imports = slices.Clone(imports)
	slices.Sort(imports)
	for _, imp := range imports {
		dep, err := b.plan(ctx, imp)
		if err != nil {
			return nil, err
		}
		switch {
		case dep == nil:
			writeHash(h, imp, imp)
		case dep.key == "":
			// Unknown, or still being planned, which is an import cycle.
			n.cycle = true
			writeHash(h, imp, "")
		default:
			n.deps = append(n.deps, dep)
			writeHash(h, imp, dep.key)
		}
	}
	n.key = hex.EncodeToString(h.Sum(nil))

	if set := b.lookup(ctx, pkgPath, n.key); set != nil {
		n.facts.Store(&depFacts{key: n.key, set: set, complete: true})
	} else {
		b.missing = append(b.missing, n)
	}
	return n, nil
}

// compute fills in the missing facts, on as many as workers goroutines. The
// only error is ctx's; what was computed by then is kept.
func (b *factBatch) compute(ctx context.Context, workers int) error {
	if len(b.missing) == 0 {
		return ctx.Err()
	}
	ready := b.queue()
	var left atomic.Int64
	left.Store(int64(len(b.missing)))
	var wg sync.WaitGroup
	for range min(max(workers, 1), len(b.missing)) {
		wg.Go(func() {
			for n := range ready {
				// A canceled batch still walks the graph, so that the queue
				// drains and closes.
				if ctx.Err() == nil {
					b.computeNode(ctx, n)
				}
				for _, dependent := range n.dependents {
					if dependent.waiting.Add(-1) == 0 {
						ready <- dependent
					}
				}
				if left.Add(-1) == 0 {
					close(ready)
				}
			}
		})
	}
	wg.Wait()
	b.missing = nil
	return ctx.Err()
}

// queue links the missing nodes to their dependents and returns a channel,
// wide enough for all of them, that holds those that can start.
func (b *factBatch) queue() chan *factNode {
	for _, n := range b.missing {
		for _, dep := range n.deps {
			if dep.facts.Load() == nil {
				n.waiting.Add(1)
				dep.dependents = append(dep.dependents, n)
			}
		}
	}
	ready := make(chan *factNode, len(b.missing))
	for _, n := range b.missing {
		if n.waiting.Load() == 0 {
			ready <- n
		}
	}
	return ready
}

// computeNode computes and keeps the facts of one package, whose imports
// are done.
func (b *factBatch) computeNode(ctx context.Context, n *factNode) {
	complete := n.sourcesRead && !n.cycle
	for _, dep := range n.deps {
		f := dep.facts.Load()
		complete = complete && f != nil && f.complete
	}
	set, clean := b.analyzeDependency(ctx, n)
	if ctx.Err() != nil {
		return
	}
	f := &depFacts{key: n.key, set: set, complete: complete && clean}
	if f.complete {
		b.keep(n.path, *f)
	}
	n.facts.Store(f)
}

func writeHash(h hash.Hash, parts ...string) {
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
}

func sourcePath(dir, file string) string {
	if filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(dir, file)
}

// immutable reports whether dir's files never change once written.
func (d *Driver) immutable(dir string) bool {
	return slices.ContainsFunc(d.immutableDirs, func(root string) bool {
		rel, err := filepath.Rel(root, dir)
		return err == nil && filepath.IsLocal(rel)
	})
}

// hashSources adds the identity of a package's sources to h. It returns what
// it read of them, for the check to work on the very bytes the key is of.
func (b *factBatch) hashSources(h hash.Hash, dir string, goFiles []string) (sources map[string][]byte, clean bool) {
	if b.d.immutable(dir) {
		writeHash(h, dir)
		return nil, true
	}
	sources = make(map[string][]byte, len(goFiles))
	files := slices.Clone(goFiles)
	slices.Sort(files)
	ok := true
	for _, name := range files {
		path := sourcePath(dir, name)
		content, err := b.d.readFile(path)
		if err != nil {
			ok = false
			continue
		}
		sources[path] = content
		sum := sha256.Sum256(content)
		writeHash(h, name, string(sum[:]))
	}
	return sources, ok
}

// lookup returns the set already computed for key, from memory or the store.
func (b *factBatch) lookup(ctx context.Context, pkgPath, key string) *factSet {
	b.d.mu.Lock()
	have, ok := b.d.facts[pkgPath]
	b.d.mu.Unlock()
	if ok && have.key == key {
		return have.set
	}
	if b.d.store == nil {
		return nil
	}
	blob, ok, err := b.d.store.Get(ctx, store.Hash(key))
	if err != nil || !ok {
		return nil
	}
	set, ok := decodeFacts(blob, key)
	if !ok {
		return nil
	}
	b.remember(pkgPath, depFacts{key: key, set: set, complete: true})
	return set
}

func (b *factBatch) remember(pkgPath string, f depFacts) {
	b.d.mu.Lock()
	defer b.d.mu.Unlock()
	b.d.facts[pkgPath] = f
}

// keep remembers a freshly computed set and persists it.
func (b *factBatch) keep(pkgPath string, f depFacts) {
	b.remember(pkgPath, f)
	if b.d.store == nil {
		return
	}
	blob, err := f.set.encode(f.key)
	if err == nil {
		err = b.d.store.Put(store.Hash(f.key), blob)
	}
	if err != nil {
		b.d.logger.Debug("analysis: persist facts", "package", pkgPath, "err", err)
	}
}

// recordingImporter notes whether any import failed, which may be transient:
// export data appears as the workspace is indexed.
type recordingImporter struct {
	types.ImporterFrom
	failed bool
}

// Import implements types.Importer.
func (r *recordingImporter) Import(path string) (*types.Package, error) {
	return r.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (r *recordingImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	pkg, err := r.ImporterFrom.ImportFrom(path, dir, mode)
	if err != nil {
		r.failed = true
		return nil, fmt.Errorf("analysis: import %s: %w", path, err)
	}
	return pkg, nil
}

// factMarkers names, for the analyzers whose facts can only come from
// sources containing it, the text a package needs to have.
var factMarkers = map[*goanalysis.Analyzer]string{
	// Print wrappers are variadic.
	printf.Analyzer:    "...",
	deprecatedAnalyzer: deprecationMarker,
	inlineAnalyzer:     "go:fix",
}

// passesFor returns what has to run over a package with these sources to
// find its facts.
func passesFor(passes []*goanalysis.Analyzer, sources map[string][]byte) []*goanalysis.Analyzer {
	var want []*goanalysis.Analyzer
	for _, a := range passes {
		marker, needed := factMarkers[a]
		if !needed || containsMarker(sources, marker) {
			want = append(want, a)
		}
	}
	return requireOrder(want)
}

func containsMarker(sources map[string][]byte, marker string) bool {
	for _, content := range sources {
		if bytes.Contains(content, []byte(marker)) {
			return true
		}
	}
	return false
}

// analyzeDependency type-checks one dependency from source and runs the
// fact-exporting analyzers over it. clean is false if the set may be missing
// facts that a later attempt would find.
func (b *factBatch) analyzeDependency(ctx context.Context, n *factNode) (set *factSet, clean bool) {
	defer func() {
		if p := recover(); p != nil {
			b.d.logger.Error("analysis: computing facts panicked", "package", n.path, "panic", p, "stack", string(debug.Stack()))
			set, clean = newFactSet(), false
		}
	}()

	sources, clean := n.sources, n.sourcesRead
	if sources == nil || !clean {
		sources, clean = b.readSources(n.dir, n.goFiles)
	}
	n.sources = nil
	passes := passesFor(b.passes, sources)
	if len(passes) == 0 {
		return newFactSet(), clean
	}
	pkg, imported := b.typeCheck(n.path, n.dir, n.goFiles, sources)
	run := &passRun{
		pkg:    pkg,
		module: b.d.dependencyModule(n.dir),
		facts:  newPassFacts(pkg.Types, b.lookupFacts),
		report: func(*goanalysis.Analyzer, *goanalysis.Diagnostic) {},
	}
	if err := b.d.run(ctx, run, runnable(passes, pkg.Broken || lacksTypes(pkg))); err != nil {
		return newFactSet(), false
	}
	return run.facts.exported(), clean && imported
}

// readSources returns the content of a package's files by path. clean is
// false if one could not be read.
func (b *factBatch) readSources(dir string, goFiles []string) (sources map[string][]byte, clean bool) {
	sources, clean = make(map[string][]byte, len(goFiles)), true
	for _, name := range goFiles {
		path := sourcePath(dir, name)
		content, err := b.d.readFile(path)
		if err != nil {
			clean = false
			continue
		}
		sources[path] = content
	}
	return sources, clean
}

// typeCheck checks a dependency from sources. imported is false if an import
// failed.
func (b *factBatch) typeCheck(pkgPath, dir string, goFiles []string, sources map[string][]byte) (pkg *Package, imported bool) {
	files := make([]*ast.File, 0, len(goFiles))
	broken := false
	for _, name := range goFiles {
		path := sourcePath(dir, name)
		content, ok := sources[path]
		if !ok {
			continue
		}
		file, err := parser.ParseFile(b.fset, path, content, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			broken = true
		}
		// A file importing "C" cannot be checked from source, and checking it
		// against a stand-in leaves expressions without types, on which
		// analyzers panic. The rest of the package is analyzed without it.
		if file != nil && !importsC(file) {
			files = append(files, file)
		}
	}

	imp := &recordingImporter{ImporterFrom: b.imp}
	var typeErrs []types.Error
	var info *types.Info
	var tpkg *types.Package
	conf := types.Config{
		Importer: imp,
		Sizes:    b.d.sizes,
		Error: func(err error) {
			if terr, ok := errors.AsType[types.Error](err); ok {
				typeErrs = append(typeErrs, terr)
			}
		},
	}
	// The workers share b.imp, so another one's decode can be setting an
	// import list this check reads.
	typecheck.RetryTornImports(func() {
		typeErrs = nil
		info = &types.Info{
			Defs:         make(map[*ast.Ident]types.Object),
			Uses:         make(map[*ast.Ident]types.Object),
			Selections:   make(map[*ast.SelectorExpr]*types.Selection),
			Types:        make(map[ast.Expr]types.TypeAndValue),
			Scopes:       make(map[ast.Node]*types.Scope),
			Instances:    make(map[*ast.Ident]types.Instance),
			Implicits:    make(map[ast.Node]types.Object),
			FileVersions: make(map[*ast.File]string),
		}
		tpkg, _ = conf.Check(pkgPath, b.fset, files, info)
	})

	return &Package{
		Path:       pkgPath,
		Dir:        dir,
		Fset:       b.fset,
		Files:      files,
		Types:      tpkg,
		Info:       info,
		TypeErrors: typeErrs,
		Broken:     broken || len(typeErrs) > 0,
		ReadFile: func(name string) ([]byte, error) {
			if content, ok := sources[name]; ok {
				return content, nil
			}
			return b.d.readFile(name)
		},
	}, !imp.failed
}

func importsC(f *ast.File) bool {
	return slices.ContainsFunc(f.Imports, func(spec *ast.ImportSpec) bool { return spec.Path.Value == `"C"` })
}
