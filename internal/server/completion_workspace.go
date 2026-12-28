package server

import (
	"bytes"
	"context"
	"go/parser"
	"go/token"
	"go/types"
	"hash/maphash"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/langfeat"
)

// completionCache holds what completion derives from the workspace and
// keeps between requests.
type completionCache struct {
	std    sourceLibrary
	shared sharedTrees // of every session; used on the primary only

	mu sync.Mutex
	// deprecated holds, per source file, the deprecated names it declares.
	deprecated map[string]deprecatedFile
}

type deprecatedFile struct {
	version fileVersion
	names   map[string]bool
}

// fileVersion tells versions of a source file apart: by its content while
// it is open in the editor, and by its metadata otherwise, which spares
// reading dependencies again on every request.
type fileVersion struct {
	modTime time.Time
	size    int64
	hash    uint64
}

// deprecationBudget bounds the time one request spends reading sources for
// deprecation notices; what is not read yet is answered as not deprecated.
const deprecationBudget = 5 * time.Millisecond

var deprecationSeed = maphash.MakeSeed()

// importablePaths returns the packages an import spec can name: those of the
// import graph, the whole standard library and the required modules. ok is
// false if ctx ended before the latter two were listed.
func (s *Server) importablePaths(ctx context.Context, ws *workspace) (paths []string, ok bool) {
	seen := map[string]bool{}
	add := func(path string) {
		if !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	for path, pkg := range ws.snap.Packages {
		// The graph holds, without a name, the paths that are imported but
		// have no package.
		if pkg.Name != "" && pkg.Name != mainPackage && pkg.ForTest == "" {
			add(path)
		}
	}
	trees, ok := s.completionTrees(ctx, ws)
	for _, tree := range trees {
		for path := range tree.dirs {
			add(path)
		}
	}
	slices.Sort(paths)
	return paths, ok
}

// deprecatedLookup returns the test completion applies to objects of other
// packages: whether their declaration's documentation says they are
// deprecated. It covers package-level names and methods.
func (s *Server) deprecatedLookup(ctx context.Context, ws *workspace) func(types.Object) bool {
	deadline := time.Now().Add(deprecationBudget)
	perPackage := map[string]map[string]bool{}
	return func(obj types.Object) bool {
		pkg := obj.Pkg()
		if pkg == nil {
			return false
		}
		key, ok := declKey(obj)
		if !ok {
			return false
		}
		names, ok := perPackage[pkg.Path()]
		if !ok {
			names = s.deprecatedInPackage(ctx, ws, pkg.Path(), deadline)
			perPackage[pkg.Path()] = names
		}
		return names[key]
	}
}

// deprecatedInPackage returns the keys (see declKey) of the deprecated
// declarations of the package at path, as far as reading them ends before
// deadline.
func (s *Server) deprecatedInPackage(ctx context.Context, ws *workspace, path string, deadline time.Time) map[string]bool {
	names := map[string]bool{}
	meta, ok := ws.snap.Packages[path]
	if !ok {
		return names
	}
	for _, file := range meta.GoFiles {
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		maps.Copy(names, s.deprecatedIn(file))
	}
	return names
}

// declKey names a package-level object, or a method as "Type.Method". Fields
// are not covered: an object does not say which type declares it.
func declKey(obj types.Object) (string, bool) {
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
		return methodKey(fn)
	}
	if obj.Parent() == nil || obj.Parent() != obj.Pkg().Scope() {
		return "", false
	}
	return obj.Name(), true
}

func methodKey(fn *types.Func) (string, bool) {
	t := fn.Signature().Recv().Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return "", false
	}
	return named.Obj().Name() + "." + fn.Name(), true
}

// deprecatedIn returns the keys (see declKey) of the deprecated declarations
// of file, parsing it only if it mentions a deprecation at all.
func (s *Server) deprecatedIn(file string) map[string]bool {
	version, src, ok := s.fileVersionOf(file)
	if !ok {
		return nil
	}
	cc := &s.completions
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cached, ok := cc.deprecated[file]; ok && cached.version == version {
		return cached.names
	}
	if src == nil {
		var err error
		if src, err = s.overlay.ReadFile(file); err != nil {
			return nil
		}
	}
	var names map[string]bool
	if bytes.Contains(src, []byte("Deprecated:")) {
		fset := token.NewFileSet()
		// A file that does not parse in full still yields what did.
		f, _ := parser.ParseFile(fset, file, src, parser.ParseComments|parser.SkipObjectResolution)
		if f != nil {
			names = langfeat.DeprecatedNames(f)
		}
	}
	if cc.deprecated == nil {
		cc.deprecated = map[string]deprecatedFile{}
	}
	cc.deprecated[file] = deprecatedFile{version: version, names: names}
	return names
}

// fileVersionOf returns file's current version, and its content if telling
// the version required reading it.
func (s *Server) fileVersionOf(file string) (fileVersion, []byte, bool) {
	if s.overlay.IsOpen(file) {
		src, err := s.overlay.ReadFile(file)
		if err != nil {
			return fileVersion{}, nil, false
		}
		return fileVersion{size: int64(len(src)), hash: maphash.Bytes(deprecationSeed, src)}, src, true
	}
	info, err := os.Stat(file)
	if err != nil {
		return fileVersion{}, nil, false
	}
	return fileVersion{modTime: info.ModTime(), size: info.Size()}, nil, true
}
