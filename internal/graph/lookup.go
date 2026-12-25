package graph

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Lookup loads the packages at paths, and everything they import, under opts,
// without loading the workspace. A path the go command cannot provide is in
// the result with no GoFiles and its Errors.
//
// It never changes go.mod: the paths may be imports nobody has saved, so
// -mod=mod, which would have go add a requirement for them, is overridden.
func Lookup(ctx context.Context, opts Options, paths []string) (map[string]*Package, error) {
	cfg := &packages.Config{
		Context:    ctx,
		Mode:       loadMode,
		Dir:        opts.Dir,
		BuildFlags: opts.BuildFlags,
		Env:        opts.environ(),
	}
	env, err := loadGoEnv(cfg)
	if err != nil {
		return nil, fmt.Errorf("graph: look up %s: %w", strings.Join(paths, " "), err)
	}
	if mayRewriteGoMod(cfg.BuildFlags, strings.Fields(env.GOFLAGS)) {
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
	next.loadOpts, next.build, next.buildFlagsFP = s.loadOpts, s.build, s.buildFlagsFP
	maps.Copy(added, s.extra)
	next.extra, next.extraDigest = added, moduleContentDigest(s.dir)
	return next
}

// Keep returns s, a newer load of prev's workspace, extended by the packages
// prev was extended with, provided the configuration and the module files are
// still those they were looked up under.
func (s *Snapshot) Keep(prev *Snapshot) *Snapshot {
	if len(prev.extra) == 0 || prev.ConfigKey() != s.ConfigKey() || prev.extraDigest != moduleContentDigest(s.dir) {
		return s
	}
	return s.With(prev.extra)
}
