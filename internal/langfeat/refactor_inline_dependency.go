package langfeat

import (
	"context"
	"go/ast"
	"go/build/constraint"
	"go/token"
	"go/types"
	"go/version"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/check"
)

// DependencyWorkspace is a [Workspace] that also serves the packages outside
// it, for refactorings that only read them.
type DependencyWorkspace interface {
	Workspace
	// Dependency returns the package at pkgPath, which is not in the
	// workspace, checked with its function bodies.
	Dependency(ctx context.Context, pkgPath string) (*Dependency, error)
	// CompilesWith reports whether cp's package still type-checks with content
	// in place of the file at path.
	CompilesWith(ctx context.Context, cp *check.CheckedPackage, path string, content []byte) (bool, error)
}

// Dependency is a package outside the workspace.
type Dependency struct {
	Package *check.CheckedPackage
	// GoVersion is the language version of the package's module.
	GoVersion string
	// Standard reports whether the package is the standard library's.
	Standard bool
}

// perIterationLoops is the language version from which a loop variable is new
// in each iteration.
const perIterationLoops = "go1.22"

// dependencyCallee returns the package outside the workspace declaring fn.
func (c *actionContext) dependencyCallee(fn *types.Func) (*Dependency, bool) {
	ws, ok := c.q.Workspace.(DependencyWorkspace)
	if !ok || ws.Contains(fn.Pkg().Path()) {
		return nil, false
	}
	dep, err := ws.Dependency(c.context(), fn.Pkg().Path())
	return dep, err == nil
}

// context returns the context bounding the loading of other packages.
func (c *actionContext) context() context.Context {
	if c.q.Context == nil {
		return context.Background()
	}
	return c.q.Context
}

// admits reports whether the body of fn may be copied out of dep into the
// queried file, as far as that can be told before doing it.
func (c *actionContext) admits(dep *Dependency, fn *types.Func) bool {
	file, decl := declarationOf(dep.Package, fn)
	if decl == nil || decl.Body == nil || constrained(dep.Package.FileSet(), file) {
		return false
	}
	// The standard library is the toolchain's: what of it needs a newer
	// language than the caller's fails to type-check there.
	if dep.Standard || c.q.GoVersion == "" || dep.GoVersion == "" {
		return true
	}
	if version.Compare(c.q.GoVersion, dep.GoVersion) < 0 {
		return false
	}
	return version.Compare(dep.GoVersion, perIterationLoops) >= 0 ||
		version.Compare(c.q.GoVersion, perIterationLoops) < 0 || !hasLoop(decl.Body)
}

// copyable reports whether code outside the standard library may import path,
// which a file of dep does.
func (dep *Dependency) copyable(path string) bool {
	if path == "C" || path == "vendor" || strings.HasPrefix(path, "vendor/") {
		return false
	}
	// The standard library imports the modules it vendors by their own paths.
	first, _, _ := strings.Cut(path, "/")
	return !dep.Standard || !strings.Contains(first, ".")
}

// stillCompiles reports whether the queried package type-checks after edits.
func (c *actionContext) stillCompiles(edits []Edit) bool {
	ws, ok := c.q.Workspace.(DependencyWorkspace)
	if !ok {
		return false
	}
	out, err := splice(c.text, edits)
	if err != nil {
		return false
	}
	compiles, err := ws.CompilesWith(c.context(), c.cp, c.q.File, out)
	return err == nil && compiles
}

func hasLoop(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			found = true
		}
		return !found
	})
	return found
}

// constrained reports whether file is built only for some targets, where what
// it does is not what the package does for the others.
func constrained(fset *token.FileSet, file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		if slices.ContainsFunc(group.List, func(c *ast.Comment) bool {
			return constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text)
		}) {
			return true
		}
	}
	name := strings.TrimSuffix(filepath.Base(fset.Position(file.Package).Filename), ".go")
	parts := strings.Split(name, "_")
	return len(parts) > 1 && targetNames[parts[len(parts)-1]]
}

// targetNames holds the GOOS and GOARCH values a file name is constrained by.
var targetNames = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true,
	"illumos": true, "ios": true, "js": true, "linux": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true, "windows": true,
	"386": true, "amd64": true, "arm": true, "arm64": true, "loong64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true, "ppc64": true,
	"ppc64le": true, "riscv64": true, "s390x": true, "wasm": true,
}
