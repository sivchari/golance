package server

import (
	"bytes"
	"context"
	"go/parser"
	"go/token"
	"go/types"
	"hash/maphash"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/langfeat"
)

// completionCache holds what completion derives from the workspace and
// keeps between requests.
type completionCache struct {
	mu sync.Mutex
	// stdlib lists the standard library's packages, found under goroot.
	goroot string
	stdlib []string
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
// import graph and the whole standard library.
func (s *Server) importablePaths(ws *workspace) []string {
	seen := map[string]bool{}
	var out []string
	add := func(path string) {
		if !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	for path, pkg := range ws.snap.Packages {
		if pkg.Name != "main" && pkg.ForTest == "" {
			add(path)
		}
	}
	for _, path := range s.completions.standardPackages(ws) {
		add(path)
	}
	slices.Sort(out)
	return out
}

// standardPackages lists the standard library, locating it through a package
// of it that the import graph holds: every program depends on "runtime".
func (cc *completionCache) standardPackages(ws *workspace) []string {
	pkg, ok := ws.snap.Packages["runtime"]
	if !ok || pkg.Dir == "" {
		return nil
	}
	root := filepath.Dir(pkg.Dir)

	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.goroot == root {
		return cc.stdlib
	}
	cc.goroot, cc.stdlib = root, packagesUnder(root)
	return cc.stdlib
}

// packagesUnder returns the importable package paths of the source tree at
// root, a GOROOT's "src". An unreadable directory only leaves its packages
// out.
func packagesUnder(root string) []string {
	found := map[string]bool{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil //nolint:nilerr // keep walking past what cannot be read
		case d.IsDir():
			if path != root && unimportableDir(d.Name()) {
				return filepath.SkipDir
			}
		case strings.HasSuffix(d.Name(), ".go") && !strings.HasSuffix(d.Name(), "_test.go"):
			if rel, err := filepath.Rel(root, filepath.Dir(path)); err == nil && rel != "." && rel != "builtin" {
				found[filepath.ToSlash(rel)] = true
			}
		}
		return nil
	})
	return slices.Sorted(maps.Keys(found))
}

// unimportableDir reports whether a GOROOT directory of this name holds
// nothing a program outside GOROOT can import.
func unimportableDir(name string) bool {
	switch name {
	case "testdata", "vendor", "internal", "cmd":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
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
