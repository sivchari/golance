package depcheck

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
)

// CheckDecls type-checks pkgPath's declarations into fset, resolving every
// import through imp, and returns the resulting package together with the
// first type error reported ("" if none).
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
	_, files, err := p.parsePackage(pkgPath, fset, parser.SkipObjectResolution, readFile)
	if err != nil {
		return nil, "", err
	}
	var firstErr string
	conf := types.Config{
		Importer:         imp,
		IgnoreFuncBodies: true,
		Error: func(err error) {
			if firstErr == "" {
				firstErr = err.Error()
			}
		},
	}
	pkg, _ := conf.Check(pkgPath, fset, files, nil)
	p.mu.Lock()
	p.checked++
	p.mu.Unlock()
	return pkg, firstErr, nil
}

// parsePackage parses pkgPath's GoFiles into fset, reading each through
// readFile when it is non-nil and from disk otherwise, and returns them with
// the package's directory.
func (p *Provider) parsePackage(pkgPath string, fset *token.FileSet, mode parser.Mode, readFile func(path string) ([]byte, error)) (string, []*ast.File, error) {
	dir, goFiles, _, ok := p.meta.Package(pkgPath)
	if !ok {
		return "", nil, fmt.Errorf("depcheck: %s is not known to the import graph", pkgPath)
	}
	if len(goFiles) == 0 {
		return "", nil, fmt.Errorf("depcheck: %s (%s) has no Go files", pkgPath, dir)
	}

	files := make([]*ast.File, 0, len(goFiles))
	for _, path := range goFiles {
		var src any
		if readFile != nil {
			data, err := readFile(path)
			if err != nil {
				return "", nil, fmt.Errorf("depcheck: read %s: %w", path, err)
			}
			src = data
		}
		f, err := parser.ParseFile(fset, path, src, mode)
		if err != nil {
			return "", nil, fmt.Errorf("depcheck: parse %s: %w", path, err)
		}
		// A cgo file (one importing the pseudo-package "C") cannot be
		// declaration-checked from raw source: "C" resolves to nothing the
		// import graph can name, and the file's declarations lean on cgo
		// preprocessing this checker never runs. Skipping the file loses its
		// declarations from the checked package — the same bounded
		// degradation any raw-source check of a cgo package has — instead
		// of failing the whole package (observed: net/cgo_linux.go marking
		// net, and transitively net/http and crypto/tls, Incomplete on
		// GOOS=linux).
		if importsCgo(f) {
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return "", nil, fmt.Errorf("depcheck: %s (%s) has only cgo files; cannot declaration-check", pkgPath, dir)
	}
	return dir, files, nil
}

// NewPlaceholder returns an empty, complete package standing in for an
// import of pkgPath that could not be resolved.
func NewPlaceholder(pkgPath string) *types.Package {
	pkg := types.NewPackage(pkgPath, placeholderName(pkgPath))
	pkg.MarkComplete()
	return pkg
}
