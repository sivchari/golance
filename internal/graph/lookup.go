package graph

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"
)

// Finder looks up packages a loaded graph lacks. It reads the go command's
// GOFLAGS once per configuration, and again once go env -w has changed them:
// asking takes a run of the go command, which every lookup would otherwise
// wait for. The zero value is ready to use. It is safe for concurrent use.
type Finder struct {
	mu    sync.Mutex
	key   string
	flags []string
	known bool
	// reads counts the runs of go env; tests observe it.
	reads int
}

// Lookup loads the packages at paths, and everything they import, under opts,
// without loading the workspace. A path the go command cannot provide is in
// the result with no GoFiles and its Errors.
//
// It never changes go.mod: the paths may be imports nobody has saved, so
// -mod=mod, which would have go add a requirement for them, is overridden.
func (f *Finder) Lookup(ctx context.Context, opts Options, paths []string) (map[string]*Package, error) {
	roots, err := f.load(ctx, &opts, &packages.Config{}, paths)
	if err != nil {
		return nil, err
	}
	return fromPackages(visited(roots), nil), nil
}

// LookupDirs is Lookup for the packages of the directories dirs, which it loads
// as Load loads the workspace, reading the files of overlay, by path, in place
// of those on disk. Those of dirs are roots.
func (f *Finder) LookupDirs(ctx context.Context, opts Options, dirs []string, overlay map[string][]byte) (map[string]*Package, error) {
	roots, err := f.load(ctx, &opts, &packages.Config{Tests: true, Overlay: overlay}, dirs)
	if err != nil {
		return nil, err
	}
	rootSet := make(map[string]bool, len(roots))
	for _, p := range roots {
		if p.ForTest == "" && !isSyntheticTestBinary(p) {
			rootSet[p.PkgPath] = true
		}
	}
	pkgs := fromPackages(visited(withoutTestMains(roots)), rootSet)
	excludeDirectories(pkgs, opts.Dir, opts.appliedFilters())
	return pkgs, nil
}

// load runs the go command for patterns under opts and what cfg already says.
func (f *Finder) load(ctx context.Context, opts *Options, cfg *packages.Config, patterns []string) ([]*packages.Package, error) {
	goflags, err := f.goFlags(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("graph: look up %s: %w", strings.Join(patterns, " "), err)
	}
	cfg.Context, cfg.Mode, cfg.Dir = ctx, loadMode, opts.Dir
	cfg.BuildFlags, cfg.Env = opts.BuildFlags, opts.environ()
	if mayRewriteGoMod(cfg.BuildFlags, goflags) {
		cfg.BuildFlags = append(slices.Clone(cfg.BuildFlags), "-mod=readonly")
	}
	loaded, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("graph: look up %s: %w", strings.Join(patterns, " "), err)
	}
	return loaded, nil
}

// visited returns roots and every package they import.
func visited(roots []*packages.Package) []*packages.Package {
	var all []*packages.Package
	packages.Visit(roots, func(p *packages.Package) bool {
		all = append(all, p)
		return true
	}, nil)
	return all
}

// Prime reads what Lookup needs to know under opts, ahead of the first one.
func (f *Finder) Prime(ctx context.Context, opts Options) error {
	_, err := f.goFlags(ctx, &opts)
	return err
}

// goFlags returns the GOFLAGS the go command uses under opts.
func (f *Finder) goFlags(ctx context.Context, opts *Options) ([]string, error) {
	env := opts.environ()
	key := strings.Join([]string{opts.Dir, opts.ConfigKey(), goEnvStamp(env)}, "\x00")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.known && f.key == key {
		return f.flags, nil
	}
	info, err := loadGoEnv(&packages.Config{Context: ctx, Dir: opts.Dir, Env: env})
	if err != nil {
		return nil, err
	}
	f.reads++
	f.key, f.flags, f.known = key, strings.Fields(info.GOFLAGS), true
	return f.flags, nil
}

// goEnvStamp identifies the state of the file go env -w writes under env.
func goEnvStamp(env []string) string {
	path := envLookup(env, "GOENV")
	switch path {
	case "off":
		return path
	case "":
		dir, err := os.UserConfigDir()
		if err != nil {
			return ""
		}
		path = filepath.Join(dir, "go", "env")
	}
	info, err := os.Stat(path)
	if err != nil {
		return path
	}
	return fmt.Sprintf("%s %d %d", path, info.ModTime().UnixNano(), info.Size())
}

// mayRewriteGoMod reports whether the flags of any of args set -mod=mod.
func mayRewriteGoMod(args ...[]string) bool {
	return slices.ContainsFunc(slices.Concat(args...), func(a string) bool {
		return strings.TrimLeft(a, "-") == "mod=mod"
	})
}

// With returns s extended by those of pkgs, the result of a Lookup, that have
// files and s holds none for, or s itself if there is none. None of them is a
// root.
func (s *Snapshot) With(pkgs map[string]*Package) *Snapshot {
	merged := maps.Clone(s.Packages)
	added := make(map[string]*Package)
	for path, pkg := range pkgs {
		// A path without a package must stay unknown, to be looked up again.
		if old, ok := merged[path]; len(pkg.GoFiles) == 0 || ok && len(old.GoFiles) > 0 {
			continue
		}
		p := *pkg
		p.Root, p.build = false, s.build
		merged[path], added[path] = &p, &p
	}
	if len(added) == 0 {
		return s
	}
	next := s.derive(merged)
	maps.Copy(added, s.extra)
	next.extra, next.extraDigest = added, moduleContentDigest(s.dir)
	return next
}

// derive returns a snapshot of pkgs, loaded as s was.
func (s *Snapshot) derive(pkgs map[string]*Package) *Snapshot {
	next := newSnapshot(pkgs, s.dir)
	next.loadOpts, next.build, next.buildFlagsFP, next.toolchain = s.loadOpts, s.build, s.buildFlagsFP, s.toolchain
	next.modules, next.extra, next.extraDigest = s.modules, s.extra, s.extraDigest
	return next
}

// Edited returns s as the editor has it: with those of added, the result of a
// LookupDirs, that s has no files for, and with Importers and ClosureUnits also
// counting imports, which holds by importing package what only unsaved content
// imports. It returns s itself if there is neither.
func (s *Snapshot) Edited(added map[string]*Package, imports map[string][]string) *Snapshot {
	if len(added) == 0 && len(imports) == 0 {
		return s
	}
	merged := maps.Clone(s.Packages)
	unsaved := false
	for path, pkg := range added {
		if old, ok := merged[path]; ok && len(old.GoFiles) > 0 {
			continue
		}
		p := *pkg
		p.build, p.Unsaved = s.build, true
		merged[path], unsaved = &p, true
	}
	next := s.derive(merged)
	next.unsaved = unsaved
	for importer, paths := range imports {
		for _, path := range paths {
			if _, ok := merged[path]; ok && !slices.Contains(next.revDeps[path], importer) {
				next.revDeps[path] = append(next.revDeps[path], importer)
				slices.Sort(next.revDeps[path])
			}
		}
	}
	return next
}

// Saved returns s as what reads the files a package lists needs it: a package
// Edited added lists those that are on disk, and is left out if none is.
func (s *Snapshot) Saved() *Snapshot {
	if !s.unsaved {
		return s
	}
	missing := func(path string) bool {
		_, err := os.Stat(path)
		return err != nil
	}
	saved := maps.Clone(s.Packages)
	for path, pkg := range s.Packages {
		if !pkg.Unsaved {
			continue
		}
		p := *pkg
		p.GoFiles = slices.DeleteFunc(slices.Clone(p.GoFiles), missing)
		p.TestGoFiles = slices.DeleteFunc(slices.Clone(p.TestGoFiles), missing)
		if len(p.GoFiles) == 0 && len(p.TestGoFiles) == 0 {
			delete(saved, path)
			continue
		}
		saved[path] = &p
	}
	return s.derive(saved)
}

// Keep returns s, a newer load of prev's workspace, extended by the packages
// prev was extended with, provided the configuration and the module files are
// still those they were looked up under.
func (s *Snapshot) Keep(prev *Snapshot) *Snapshot {
	if len(prev.extra) == 0 || prev.ConfigKey() != s.ConfigKey() || prev.toolchain.ID() != s.toolchain.ID() || prev.extraDigest != moduleContentDigest(s.dir) {
		return s
	}
	return s.With(prev.extra)
}
