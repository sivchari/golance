package server

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"
	"weak"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/modfeat"
)

// requiredModule is a module a go.mod requires, and the directory holding it.
type requiredModule struct {
	path, dir string
	local     bool // a directory replacement, whose files can change
}

// requiredModules returns the modules that the go.mod files of root's
// workspace require, at the highest version any of them does, leaving out
// the workspace's own. A build from a vendor directory can import nothing
// else, so there are none for one.
func (s *Server) requiredModules(root string) []requiredModule {
	dirs, top, work := s.moduleDirs(root)
	if vendored(top) || slices.ContainsFunc(dirs, vendored) {
		return nil
	}
	type selection struct {
		version, dir string         // as required by the go.mod in dir
		target       module.Version // what that go.mod replaces it with
	}
	selected := map[string]selection{}
	own := map[string]bool{}
	for _, dir := range dirs {
		name := filepath.Join(dir, goModFile)
		text, err := os.ReadFile(filepath.Clean(name))
		f, _ := modfeat.ParseMod(name, text)
		if err != nil || f == nil || f.Module == nil {
			continue
		}
		own[f.Module.Mod.Path] = true
		for _, req := range f.Require {
			if old, ok := selected[req.Mod.Path]; !ok || semver.Compare(req.Mod.Version, old.version) > 0 {
				selected[req.Mod.Path] = selection{version: req.Mod.Version, dir: dir, target: modfeat.Replaced(f, req.Mod)}
			}
		}
	}
	var out []requiredModule
	for path, sel := range selected {
		if own[path] {
			continue
		}
		base, target := sel.dir, sel.target
		required := module.Version{Path: path, Version: sel.version}
		if work != nil {
			if replaced := modfeat.Replaced(work, required); replaced != required {
				base, target = top, replaced
			}
		}
		if dir, ok := s.moduleSource(base, target); ok {
			out = append(out, requiredModule{path: path, dir: dir, local: target.Version == ""})
		}
	}
	slices.SortFunc(out, func(a, b requiredModule) int { return cmp.Compare(a.path, b.path) })
	return out
}

// moduleDirs returns the directories of the modules root builds, that of the
// go.work or go.mod naming them, and the replacements of a go.work, which
// override theirs.
func (s *Server) moduleDirs(root string) (dirs []string, top string, work *modfile.File) {
	if name := graph.FindWorkFile(root, cmp.Or(s.goEnv()[envGOWORK], os.Getenv(envGOWORK))); name != "" {
		text, err := os.ReadFile(filepath.Clean(name))
		if f, _ := modfeat.ParseWork(name, text); err == nil && f != nil {
			return graph.WorkModuleDirs(name), filepath.Dir(name), &modfile.File{Replace: f.Replace}
		}
	}
	top = nearestDirWith(root, goModFile)
	if top != "" {
		dirs = []string{top}
	}
	return dirs, top, nil
}

// vendored reports whether the module or workspace in dir builds from its
// vendor directory.
func vendored(dir string) bool {
	_, err := os.Stat(filepath.Clean(filepath.Join(dir, vendorDir, "modules.txt")))
	return err == nil
}

// moduleTrees returns the source trees of the modules ws requires, beginning
// to list those not listed yet. A module that is not downloaded lists
// nothing.
func (s *Server) moduleTrees(ws *workspace) []*sourceTree {
	lib := &s.completions.std
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if lib.modulesOf == weak.Make(ws.snap) {
		return lib.modules
	}
	std, buildContext, _ := stdSettings(ws)
	var trees, unlisted []*sourceTree
	for _, m := range s.requiredModules(ws.root) {
		key := treeKey{module: m.path, dir: m.dir, goos: std.goos, goarch: std.goarch, tags: std.tags, cgo: std.cgo, toolchain: std.toolchain}
		create := func() *sourceTree { return newSourceTree(&key, &buildContext) }
		var tree *sourceTree
		created := true
		if m.local {
			tree = create()
		} else {
			tree, created = s.primary().completions.shared.of(&key, create)
		}
		trees = append(trees, tree)
		if created {
			unlisted = append(unlisted, tree)
		}
	}
	s.listTrees(unlisted)
	lib.modules, lib.modulesOf = trees, weak.Make(ws.snap)
	return trees
}

// listed returns those of trees listed by deadline, and whether that is all
// of them.
func listed(ctx context.Context, trees []*sourceTree, deadline time.Time) (done []*sourceTree, all bool) {
	for _, tree := range trees {
		if awaitStd(ctx, tree.done, false, deadline) {
			done = append(done, tree)
		}
	}
	return done, len(done) == len(trees)
}

// completionTrees returns the source trees completion offers packages from,
// and whether that is all of them: the standard library's, and those of the
// required modules that are listed already, which it does not wait for.
func (s *Server) completionTrees(ctx context.Context, ws *workspace) (trees []*sourceTree, all bool) {
	index, ok := s.stdIndexOf(ctx, ws, s.stdDeadline(stdIndexWait))
	modules, all := listed(ctx, s.moduleTrees(ws), s.stdDeadline(0))
	if !ok {
		return modules, false
	}
	return append([]*sourceTree{index}, modules...), all
}

// namedPackage is a package called by the name asked for.
type namedPackage struct {
	path    string
	inGraph bool        // of the import graph, so its types can be loaded
	tree    *sourceTree // where its source is listed, nil if nowhere
}

// packagesNamed returns the packages called name: those of ws's import
// graph, then, by path, those of trees that the graph lacks.
func packagesNamed(ws *workspace, name string, trees []*sourceTree) []namedPackage {
	var out []namedPackage
	at := map[string]int{}
	for _, path := range ws.pkgNameIndex[name] {
		at[path] = len(out)
		out = append(out, namedPackage{path: path, inGraph: true})
	}
	graphed := len(out)
	for _, tree := range trees {
		for _, path := range tree.byName[name] {
			if i, ok := at[path]; ok {
				out[i].tree = tree
				continue
			}
			if pkg, ok := ws.snap.Packages[path]; !ok || len(pkg.GoFiles) == 0 {
				out = append(out, namedPackage{path: path, tree: tree})
			}
		}
	}
	slices.SortFunc(out[graphed:], func(a, b namedPackage) int { return cmp.Compare(a.path, b.path) })
	return out
}

// sourceDeclares reports whether the package at importPath of tree exports
// each of symbols. known is false if it is not read by deadline.
func (s *Server) sourceDeclares(ctx context.Context, tree *sourceTree, importPath string, symbols []string, deadline time.Time) (declares, known bool) {
	pkg, ok := s.sourcePackageOf(ctx, tree, importPath, deadline)
	if !ok {
		return false, false
	}
	return !slices.ContainsFunc(symbols, func(symbol string) bool {
		return !slices.ContainsFunc(pkg.symbols, func(declared langfeat.UnimportedSymbol) bool { return declared.Name == symbol })
	}), true
}
