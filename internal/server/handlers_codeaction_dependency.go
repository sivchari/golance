package server

import (
	"context"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

var _ langfeat.DependencyWorkspace = (*actionWorkspace)(nil)

// Dependency implements langfeat.DependencyWorkspace. The check is that of
// dependency navigation, which publishes nothing for the package.
func (w *actionWorkspace) Dependency(ctx context.Context, pkgPath string) (*langfeat.Dependency, error) {
	cp, err := w.within(ctx, pkgPath, func(ctx context.Context) (*check.CheckedPackage, error) {
		dcp, err := w.ws.depProvider.PackageWithBodies(ctx, pkgPath)
		if err != nil {
			return nil, err
		}
		// After evicting a package the dependency checker can hold two
		// instances of it apart, and report errors the package does not have.
		if dcp.Incomplete() {
			return w.recheckDependency(ctx, dcp.Dir())
		}
		// The check parsed the files on disk, so their text is read there too,
		// not from a buffer that may have moved on.
		fset := w.ws.depProvider.FileSet()
		texts := map[string][]byte{}
		for _, f := range dcp.Files() {
			name := fset.PositionFor(f.FileStart, false).Filename
			if texts[name], err = os.ReadFile(filepath.Clean(name)); err != nil {
				return nil, err
			}
		}
		return check.FromSource(dcp.PkgPath(), dcp.Dir(), fset, dcp.Files(), dcp.Types(), dcp.Info(), texts), nil
	})
	if err != nil {
		return nil, err
	}
	module, goVersion := analysis.ModuleOf(cp.Dir())
	return &langfeat.Dependency{Package: cp, GoVersion: goVersion, Standard: module == "std"}, nil
}

// recheckDependency checks the package in dir as the engine checks those of
// the workspace, publishing and caching nothing.
func (w *actionWorkspace) recheckDependency(ctx context.Context, dir string) (*check.CheckedPackage, error) {
	cp, err := w.ws.engine.CheckDetached(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	// The check takes in the package's tests, whose imports a dependency's
	// users need not have.
	outsideTests := slices.DeleteFunc(slices.Clone(cp.TypeErrors()), func(e types.Error) bool {
		return strings.HasSuffix(e.Fset.PositionFor(e.Pos, false).Filename, "_test.go")
	})
	if check.UnresolvedImport(outsideTests) {
		return nil, fmt.Errorf("server: an import of %s is not resolved", cp.PkgPath())
	}
	return cp, nil
}

// CompilesWith implements langfeat.DependencyWorkspace.
func (w *actionWorkspace) CompilesWith(ctx context.Context, cp *check.CheckedPackage, path string, content []byte) (bool, error) {
	return w.ws.engine.CompilesWith(ctx, cp, path, content)
}
