package server

import (
	"cmp"
	"context"
	"fmt"
	"go/build"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// platformViews holds what is known of the dependencies as build
// configurations other than the workspace's build them, for checking the
// files its own leaves out. A view lasts as long as the graph it was asked
// under, and as long as a session without an open file does once unused.
type platformViews struct {
	mu    sync.Mutex
	graph *graph.Snapshot // the views are of
	byKey map[string]*platformView
}

// platformView is the dependencies of one configuration, as far as they have
// been asked for.
type platformView struct {
	idle *time.Timer // guarded by platformViews.mu

	// mu guards the rest and serializes lookups.
	mu       sync.Mutex
	finder   graph.Finder
	packages map[string]*graph.Package
	meta     depMetadataSource
	exports  *depexport.Cache
	fset     *token.FileSet
	cache    *typecheck.Cache
}

// view returns the view of key under snap, making it with create if there is
// none, and drops it after it has not been returned for idle, unless idle is
// negative.
func (p *platformViews) view(snap *graph.Snapshot, key string, idle time.Duration, create func(*platformView)) *platformView {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.graph != snap {
		p.dropLocked()
		p.graph, p.byKey = snap, make(map[string]*platformView)
	}
	v := p.byKey[key]
	if v == nil {
		v = &platformView{packages: make(map[string]*graph.Package), fset: token.NewFileSet(), cache: typecheck.NewCache()}
		create(v)
		p.byKey[key] = v
	}
	if v.idle != nil {
		v.idle.Stop()
	}
	if idle > 0 {
		v.idle = time.AfterFunc(idle, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.byKey[key] == v {
				delete(p.byKey, key)
			}
		})
	}
	return v
}

// drop releases every view.
func (p *platformViews) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropLocked()
}

func (p *platformViews) dropLocked() {
	for _, v := range p.byKey {
		if v.idle != nil {
			v.idle.Stop()
		}
	}
	p.graph, p.byKey = nil, nil
}

// platformImporter returns what resolves the imports of paths, and of all they
// import, as target builds them in ws. It is rename.Source.Platform.
func (s *Server) platformImporter(ctx context.Context, ws *workspace, target *build.Context, paths []string) (types.ImporterFrom, error) {
	opts := ws.snap.LoadOptions()
	opts.Dir, opts.Offline = ws.root, s.opts.Offline
	env := map[string]string{}
	maps.Copy(env, opts.Env)
	env["GOOS"], env["GOARCH"], env["CGO_ENABLED"] = target.GOOS, target.GOARCH, "0"
	if target.CgoEnabled {
		env["CGO_ENABLED"] = "1"
	}
	opts.Env = env
	// A file tagged "ignore" is in no build, and the directories holding one
	// often do not load with the tag set.
	tags := slices.DeleteFunc(slices.Clone(target.BuildTags), func(tag string) bool { return tag == "ignore" })
	if !slices.Equal(tags, ws.snap.BuildContext().BuildTags) {
		opts.BuildFlags = append(slices.Clone(opts.BuildFlags), "-tags="+strings.Join(tags, ","))
	}
	key := opts.ConfigKey()

	v := s.platforms.view(ws.snap, key, cmp.Or(s.opts.SessionIdleTimeout, defaultSessionIdleTimeout), func(v *platformView) {
		provider := depcheck.NewProvider(&v.meta, depcheck.Options{Cap: depcheck.RecommendedCap(nonRootPackageCount(ws.snap), s.resolvedIndexJobs()), Arch: target.GOARCH})
		v.exports = depexport.NewCache(s.depExportCAS, &v.meta, provider, depexport.Options{
			BuildFlagsFingerprint: ws.snap.BuildFingerprint() + "-" + key,
			GOROOT:                env["GOROOT"],
			GOModCache:            env["GOMODCACHE"],
		})
		v.exports.PreferUnsaved(s.unsavedContent)
	})
	return v.importer(ctx, ws.snap, opts, paths)
}

// importer returns v's importer once v holds paths and what they import,
// looking up under opts those it does not.
func (v *platformView) importer(ctx context.Context, snap *graph.Snapshot, opts graph.Options, paths []string) (types.ImporterFrom, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	failed := make(map[string]string)
	if missing := slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return v.packages[path] != nil }); len(missing) > 0 {
		found, err := v.finder.Lookup(ctx, opts, missing)
		if err != nil {
			return nil, err
		}
		for path, pkg := range found {
			if len(pkg.GoFiles) == 0 && len(pkg.Errors) > 0 {
				failed[path] = pkg.Errors[0]
				continue
			}
			// The workspace's own packages are never persisted.
			if own, ok := snap.Package(path); ok {
				pkg.Root = own.Root
			}
			v.packages[path] = pkg
		}
		v.meta.retarget(graph.NewSnapshot(maps.Clone(v.packages)))
	}
	// A package outside the module cache and GOROOT may have been edited since
	// it was decoded.
	var edited []string
	for path, pkg := range v.packages {
		if _, ok := v.cache.Lookup(path); ok && !depexport.Immutable(pkg.Dir) {
			edited = append(edited, path)
		}
	}
	v.cache = v.cache.Invalidate(edited)
	imp := typecheck.NewImporter(v.fset, nil, completeExports{v.exports}, v.cache)
	imp.Prefetch(ctx, paths)
	return platformImporter{ImporterFrom: imp, failed: failed}, ctx.Err()
}

// platformImporter resolves imports as another configuration builds them.
type platformImporter struct {
	types.ImporterFrom
	failed map[string]string // what the go command said of those it could not load
}

// Import implements types.Importer.
func (i platformImporter) Import(path string) (*types.Package, error) {
	return i.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (i platformImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if reason, ok := i.failed[path]; ok {
		return nil, fmt.Errorf("go list: %s", reason)
	}
	return i.ImporterFrom.ImportFrom(path, dir, mode)
}

// completeExports refuses the export data of a package that did not
// type-check: what it lacks would be taken not to exist.
type completeExports struct{ *depexport.Cache }

// ExportData implements typecheck.ExportSource.
func (e completeExports) ExportData(path string) ([]byte, bool, error) {
	data, complete, ok, err := e.ExportDataComplete(path)
	if err == nil && ok && !complete {
		return nil, false, fmt.Errorf("server: %s does not type-check for this platform", path)
	}
	return data, ok, err
}
