package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// testView holds, for one package's external test, the packages go test
// builds specially for it: the package itself with its in-package test files,
// and every workspace package that imports it. All of them are type-checked
// from source against each other, so that one check never sees two identities
// of a type, and reused until something they were derived from changes.
type testView struct {
	snap  *graph.Snapshot
	cache *typecheck.Cache
	// pkgs and imports are guarded by engineImporter.mu. imports memoizes
	// whether a package imports the one under test.
	pkgs    map[string]viewPackage
	imports map[string]bool
}

// viewPackage is one package of a testView, with the files it was checked
// from and a key of their content.
type viewPackage struct {
	pkg   *types.Package
	files []string
	key   [sha256.Size]byte
}

// externalTestImporter resolves the imports of the external test package of
// base the way go test builds them. It serves a single check.
type externalTestImporter struct {
	ei        *engineImporter
	ctx       context.Context
	base      string
	testFiles []string
	view      *testView
	// outer resolves every package go test does not build specially.
	outer    rootAwareImporter
	building map[string]bool
}

// externalTest returns the importer for the external test package of base.
// Without in-package test files, base looks the same to it as to any other
// importer, and outer serves.
func (ei *engineImporter) externalTest(ctx context.Context, outer rootAwareImporter, base string, target decodeTarget) types.ImporterFrom {
	testFiles := ei.inPackageTestFiles(base)
	if len(testFiles) == 0 {
		return outer
	}
	view := ei.testView(outer, base, testFiles, &testView{snap: ei.graphSrc.Snapshot(), cache: target.cache})
	return &externalTestImporter{
		ei: ei, ctx: ctx, base: base, testFiles: testFiles,
		view: view, outer: outer, building: make(map[string]bool),
	}
}

// inPackageTestFiles returns the _test.go files of pkgPath's own package,
// those of its external test aside, that the default build configuration
// includes.
func (ei *engineImporter) inPackageTestFiles(pkgPath string) []string {
	pkg, ok := ei.graphSrc.Snapshot().Package(pkgPath)
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(pkg.Dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		if match, err := build.Default.MatchFile(pkg.Dir, name); err != nil || !match {
			continue
		}
		path := filepath.Join(pkg.Dir, name)
		src, err := ei.rootExport.overlay.ReadFile(path)
		if err != nil {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.PackageClauseOnly)
		if err == nil && f.Name.Name == pkg.Name {
			files = append(files, path)
		}
	}
	return files
}

// testView returns base's view if it was derived from the state now
// describes and outer resolves, and otherwise installs now, emptied, as
// base's view.
func (ei *engineImporter) testView(outer rootAwareImporter, base string, testFiles []string, now *testView) *testView {
	ei.mu.Lock()
	view := ei.views[base]
	var built map[string]viewPackage
	if view != nil && view.snap == now.snap && view.cache == now.cache {
		built = maps.Clone(view.pkgs)
	}
	ei.mu.Unlock()

	fresh := built != nil
	for pkgPath, p := range built {
		files := ei.viewFiles(now.snap, base, pkgPath, testFiles)
		if !slices.Equal(files, p.files) || ei.contentKey(files) != p.key {
			fresh = false
			break
		}
	}
	if fresh && sameDependencies(outer, built) {
		return view
	}

	now.pkgs, now.imports = make(map[string]viewPackage), make(map[string]bool)
	ei.mu.Lock()
	defer ei.mu.Unlock()
	if ei.views == nil {
		ei.views = make(map[string]*testView)
	}
	// As in decodeRoot, a view of another cache only keeps it alive.
	maps.DeleteFunc(ei.views, func(_ string, v *testView) bool { return v.cache != now.cache })
	ei.views[base] = now
	return now
}

// sameDependencies reports whether outer still gives the workspace packages
// outside members that members were built against. A test sees those too, and
// one can change while the files of every member stay as they were.
func sameDependencies(outer rootAwareImporter, members map[string]viewPackage) bool {
	current := make(map[string]*types.Package)
	for _, p := range members {
		for _, dep := range p.pkg.Imports() {
			path := dep.Path()
			if _, member := members[path]; member || !outer.isRoot(path) {
				continue
			}
			got, ok := current[path]
			if !ok {
				var err error
				if got, err = outer.ImportFrom(path, "", 0); err != nil {
					return false
				}
				current[path] = got
			}
			if got != dep {
				return false
			}
		}
	}
	return true
}

// viewFiles returns the files pkgPath is checked from in base's view.
func (ei *engineImporter) viewFiles(snap *graph.Snapshot, base, pkgPath string, testFiles []string) []string {
	pkg, ok := snap.Package(pkgPath)
	if !ok {
		return nil
	}
	if pkgPath != base {
		return pkg.GoFiles
	}
	return append(slices.Clip(pkg.GoFiles), testFiles...)
}

// contentKey identifies the content of files as a check reads them now.
func (ei *engineImporter) contentKey(files []string) (key [sha256.Size]byte) {
	h := sha256.New()
	for _, path := range files {
		_, _ = io.WriteString(h, path)
		if _, _, hash, open := ei.rootExport.overlay.Get(uri.File(path)); open {
			_, _ = h.Write(hash[:])
			continue
		}
		if info, err := os.Stat(path); err == nil {
			_, _ = fmt.Fprintf(h, "\x00%d %d\x00", info.ModTime().UnixNano(), info.Size())
		}
	}
	h.Sum(key[:0])
	return key
}

// Import implements types.Importer.
func (t *externalTestImporter) Import(path string) (*types.Package, error) {
	return t.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (t *externalTestImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if path == t.base || t.outer.isRoot(path) && t.importsBase(path) {
		return t.build(path)
	}
	return t.outer.ImportFrom(path, dir, mode)
}

// importsBase reports whether path imports the package under test, directly
// or not, outside its own tests.
func (t *externalTestImporter) importsBase(path string) bool {
	t.ei.mu.Lock()
	defer t.ei.mu.Unlock()
	return t.importsBaseLocked(path)
}

func (t *externalTestImporter) importsBaseLocked(path string) bool {
	if found, ok := t.view.imports[path]; ok {
		return found
	}
	// Recorded before recursing, which ends a cycle in a malformed graph.
	t.view.imports[path] = false
	pkg, ok := t.view.snap.Package(path)
	found := ok && slices.ContainsFunc(pkg.Imports, func(imp string) bool {
		return imp == t.base || t.importsBaseLocked(imp)
	})
	t.view.imports[path] = found
	return found
}

// build returns path as the view holds it, type-checking it first if it does
// not yet. Every check sharing the view gets the same *types.Package.
func (t *externalTestImporter) build(path string) (*types.Package, error) {
	t.ei.mu.Lock()
	p, ok := t.view.pkgs[path]
	t.ei.mu.Unlock()
	if ok {
		return p.pkg, nil
	}
	// Only test files that break go test's own rule against an import cycle
	// can lead back here.
	if t.building[path] {
		return nil, fmt.Errorf("server: import cycle through %s", path)
	}
	t.building[path] = true
	defer delete(t.building, path)

	p.files = t.ei.viewFiles(t.view.snap, t.base, path, t.testFiles)
	// Taken before reading, so that a write racing the check is noticed by
	// the next one.
	p.key = t.ei.contentKey(p.files)
	pkg, err := t.ei.checkDeclarations(t.ctx, path, p.files, t)
	if err != nil {
		return nil, err
	}
	p.pkg = pkg

	t.ei.mu.Lock()
	defer t.ei.mu.Unlock()
	if first, ok := t.view.pkgs[path]; ok {
		return first.pkg, nil
	}
	t.view.pkgs[path] = p
	return pkg, nil
}
