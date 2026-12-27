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
	goflags, err := f.goFlags(&opts)
	if err != nil {
		return nil, fmt.Errorf("graph: look up %s: %w", strings.Join(paths, " "), err)
	}
	cfg := &packages.Config{
		Context:    ctx,
		Mode:       loadMode,
		Dir:        opts.Dir,
		BuildFlags: opts.BuildFlags,
		Env:        opts.environ(),
	}
	if mayRewriteGoMod(cfg.BuildFlags, goflags) {
		cfg.BuildFlags = append(slices.Clone(cfg.BuildFlags), "-mod=readonly")
	}
	loaded, err := packages.Load(cfg, paths...)
	if err != nil {
		return nil, fmt.Errorf("graph: look up %s: %w", strings.Join(paths, " "), err)
	}
	var all []*packages.Package
	packages.Visit(loaded, func(p *packages.Package) bool {
		all = append(all, p)
		return true
	}, nil)
	return fromPackages(all, nil), nil
}

// Prime reads what Lookup needs to know under opts, ahead of the first one.
func (f *Finder) Prime(opts Options) error {
	_, err := f.goFlags(&opts)
	return err
}

// goFlags returns the GOFLAGS the go command uses under opts.
func (f *Finder) goFlags(opts *Options) ([]string, error) {
	env := opts.environ()
	key := strings.Join([]string{opts.Dir, opts.ConfigKey(), goEnvStamp(env)}, "\x00")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.known && f.key == key {
		return f.flags, nil
	}
	info, err := loadGoEnv(&packages.Config{Dir: opts.Dir, Env: env})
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
	next := newSnapshot(merged, s.dir)
	next.loadOpts, next.build, next.buildFlagsFP, next.toolchain = s.loadOpts, s.build, s.buildFlagsFP, s.toolchain
	next.modules = s.modules
	maps.Copy(added, s.extra)
	next.extra, next.extraDigest = added, moduleContentDigest(s.dir)
	return next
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
