package depcheck

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"slices"

	"github.com/sivchari/golance/internal/typecheck"
)

// CheckDecls type-checks pkgPath's declarations into fset, resolving every
// import through imp, and returns the resulting package together with the
// first type error reported ("" if none).
//
// Cgo files are checked without preprocessing (types.Config.FakeImportC): a
// declaration that depends on C gets an invalid type. Type errors in a
// package with such files are not reported: they follow from those invalid
// types, the same sources always produce them, and an import imp could not
// resolve is imp's to report.
//
// Unlike Package, the result is not cached and shares nothing with p's own
// FileSet or LRU: it exists for export-data production, where the caller
// supplies every dependency already encoded and keeps only the encoded
// result. readFile supplies each Go file's content, so a caller that keys
// its output by content parses exactly the bytes it hashed.
func (p *Provider) CheckDecls(ctx context.Context, pkgPath string, fset *token.FileSet, imp types.ImporterFrom, readFile func(path string) ([]byte, error)) (*types.Package, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	// Comments and ast.Object resolution are never encoded, so neither is
	// worth paying for here.
	_, files, syntaxErr, err := p.parsePackage(pkgPath, fset, parser.SkipObjectResolution, readFile)
	if err != nil {
		return nil, "", err
	}
	var firstErr string
	var pkg *types.Package
	conf := types.Config{
		Importer:         imp,
		IgnoreFuncBodies: true,
		FakeImportC:      true,
		Error: func(err error) {
			if firstErr == "" {
				firstErr = err.Error()
			}
		},
	}
	typecheck.WithArch(p.arch)(&conf)
	typecheck.RetryTornImports(func() {
		firstErr = ""
		pkg, _ = conf.Check(pkgPath, fset, files, nil)
	})
	p.mu.Lock()
	p.checked++
	p.mu.Unlock()
	if usesCgo(files) {
		firstErr = ""
	}
	if syntaxErr != nil {
		firstErr = syntaxErr.Error()
	}
	return pkg, firstErr, nil
}

// parsePackage parses pkgPath's GoFiles into fset, reading each through
// readFile when it is non-nil and from disk otherwise, and returns them with
// the package's directory. A file that does not parse is returned as far as
// it was read, syntaxErr saying what the first such file failed on.
func (p *Provider) parsePackage(pkgPath string, fset *token.FileSet, mode parser.Mode, readFile func(path string) ([]byte, error)) (dir string, files []*ast.File, syntaxErr, err error) {
	dir, goFiles, _, ok := p.meta.Package(pkgPath)
	if !ok {
		return "", nil, nil, fmt.Errorf("depcheck: %s is not known to the import graph", pkgPath)
	}
	if len(goFiles) == 0 {
		return "", nil, nil, fmt.Errorf("depcheck: %s (%s) has no Go files", pkgPath, dir)
	}
	if readFile == nil {
		readFile = os.ReadFile
	}

	files = make([]*ast.File, 0, len(goFiles))
	for _, path := range goFiles {
		src, err := readFile(path)
		if err != nil {
			return "", nil, nil, fmt.Errorf("depcheck: read %s: %w", path, err)
		}
		f, err := typecheck.ParseDependency(fset, path, src, mode)
		if err != nil && syntaxErr == nil {
			syntaxErr = fmt.Errorf("depcheck: parse %s: %w", path, err)
		}
		files = append(files, f)
	}
	return dir, files, syntaxErr, nil
}

// usesCgo reports whether any of files imports the pseudo-package "C".
func usesCgo(files []*ast.File) bool {
	return slices.ContainsFunc(files, func(f *ast.File) bool {
		return slices.ContainsFunc(f.Imports, func(spec *ast.ImportSpec) bool {
			return spec.Path.Value == `"C"`
		})
	})
}

// NewPlaceholder returns an empty, complete package standing in for an
// import of pkgPath that could not be resolved.
func NewPlaceholder(pkgPath string) *types.Package {
	pkg := types.NewPackage(pkgPath, placeholderName(pkgPath))
	pkg.MarkComplete()
	return pkg
}
