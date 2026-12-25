package analysis

import (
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

	goanalysis "golang.org/x/tools/go/analysis"

	"github.com/sivchari/golance/internal/store"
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

// factBatch computes the facts of the packages one analysis depends on. Its
// type information is shared between them and released with it.
type factBatch struct {
	d           *Driver
	passes      []*goanalysis.Analyzer
	fingerprint string
	fset        *token.FileSet
	imp         types.ImporterFrom
	done        map[string]depFacts
}

// dependencyFacts computes the facts that passes export for every package
// pkg imports, directly or not, and returns a lookup over them.
//
// The result depends only on the sources involved: each set is computed
// from its own package and the sets of its imports, never from whatever
// happened to be analyzed earlier.
func (d *Driver) dependencyFacts(ctx context.Context, pkg *Package, passes []*goanalysis.Analyzer) (func(string) *factSet, error) {
	none := func(string) *factSet { return nil }
	if d.deps == nil || len(passes) == 0 {
		return none, nil
	}
	b := &factBatch{
		d:           d,
		passes:      requireOrder(passes),
		fingerprint: d.fingerprint(passes),
		fset:        token.NewFileSet(),
		done:        make(map[string]depFacts),
	}
	b.imp = d.deps.Importer(b.fset)
	for _, path := range importsOf(pkg.Files) {
		if _, err := b.facts(ctx, path); err != nil {
			return nil, err
		}
	}
	return func(path string) *factSet {
		if f, ok := b.done[path]; ok {
			return f.set
		}
		return b.done["vendor/"+path].set
	}, nil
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

// facts returns pkgPath's fact set, computing it and those of its imports as
// needed. The only error is ctx's: a package that cannot be analyzed has an
// empty, incomplete set.
func (b *factBatch) facts(ctx context.Context, pkgPath string) (depFacts, error) {
	if f, ok := b.done[pkgPath]; ok {
		return f, nil
	}
	if err := ctx.Err(); err != nil {
		return depFacts{}, err
	}
	if pkgPath == "C" || pkgPath == "unsafe" {
		return depFacts{key: pkgPath, complete: true}, nil
	}
	b.done[pkgPath] = depFacts{} // breaks an import cycle

	dir, goFiles, imports, ok := b.d.deps.Package(pkgPath)
	if !ok {
		return b.done[pkgPath], nil
	}

	h := sha256.New()
	writeHash(h, b.fingerprint, pkgPath, b.d.dependencyModule(dir).GoVersion)
	complete := b.hashSources(h, dir, goFiles)
	imports = slices.Clone(imports)
	slices.Sort(imports)
	for _, imp := range imports {
		dep, err := b.facts(ctx, imp)
		if err != nil {
			delete(b.done, pkgPath)
			return depFacts{}, err
		}
		writeHash(h, imp, dep.key)
		complete = complete && dep.complete
	}
	f := depFacts{key: hex.EncodeToString(h.Sum(nil)), complete: complete}

	if set := b.lookup(ctx, pkgPath, f.key); set != nil {
		f.set, f.complete = set, true
	} else {
		var clean bool
		f.set, clean = b.compute(ctx, pkgPath, dir, goFiles)
		if err := ctx.Err(); err != nil {
			delete(b.done, pkgPath)
			return depFacts{}, err
		}
		f.complete = f.complete && clean
		if f.complete {
			b.keep(pkgPath, f)
		}
	}
	b.done[pkgPath] = f
	return f, nil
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

// hashSources adds the identity of a package's sources to h.
func (b *factBatch) hashSources(h hash.Hash, dir string, goFiles []string) bool {
	if b.d.immutable(dir) {
		writeHash(h, dir)
		return true
	}
	files := slices.Clone(goFiles)
	slices.Sort(files)
	ok := true
	for _, name := range files {
		content, err := b.d.readFile(sourcePath(dir, name))
		if err != nil {
			ok = false
			continue
		}
		sum := sha256.Sum256(content)
		writeHash(h, name, string(sum[:]))
	}
	return ok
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

// compute type-checks one dependency from source and runs the fact-exporting
// analyzers over it. clean is false if the set may be missing facts that a
// later attempt would find.
func (b *factBatch) compute(ctx context.Context, pkgPath, dir string, goFiles []string) (set *factSet, clean bool) {
	defer func() {
		if p := recover(); p != nil {
			b.d.logger.Error("analysis: computing facts panicked", "package", pkgPath, "panic", p, "stack", string(debug.Stack()))
			set, clean = newFactSet(), false
		}
	}()

	pkg, clean := b.typeCheck(pkgPath, dir, goFiles)
	deps := func(path string) *factSet {
		if f, ok := b.done[path]; ok {
			return f.set
		}
		return b.done["vendor/"+path].set
	}
	run := &passRun{
		pkg:    pkg,
		module: b.d.dependencyModule(dir),
		facts:  newPassFacts(pkg.Types, deps),
		report: func(*goanalysis.Analyzer, *goanalysis.Diagnostic) {},
	}
	if err := b.d.run(ctx, run, runnable(b.passes, pkg.Broken)); err != nil {
		return newFactSet(), false
	}
	return run.facts.exported(), clean
}

func (b *factBatch) typeCheck(pkgPath, dir string, goFiles []string) (*Package, bool) {
	clean := true
	texts := make(map[string][]byte, len(goFiles))
	files := make([]*ast.File, 0, len(goFiles))
	broken := false
	for _, name := range goFiles {
		path := sourcePath(dir, name)
		content, err := b.d.readFile(path)
		if err != nil {
			clean = false
			continue
		}
		texts[path] = content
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
	conf := types.Config{
		Importer: imp,
		Sizes:    b.d.sizes,
		Error: func(err error) {
			if terr, ok := errors.AsType[types.Error](err); ok {
				typeErrs = append(typeErrs, terr)
			}
		},
	}
	info := &types.Info{
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Scopes:       make(map[ast.Node]*types.Scope),
		Instances:    make(map[*ast.Ident]types.Instance),
		Implicits:    make(map[ast.Node]types.Object),
		FileVersions: make(map[*ast.File]string),
	}
	tpkg, _ := conf.Check(pkgPath, b.fset, files, info)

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
			if content, ok := texts[name]; ok {
				return content, nil
			}
			return b.d.readFile(name)
		},
	}, clean && !imp.failed
}

func importsC(f *ast.File) bool {
	return slices.ContainsFunc(f.Imports, func(spec *ast.ImportSpec) bool { return spec.Path.Value == `"C"` })
}
