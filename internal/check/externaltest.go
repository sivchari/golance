package check

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"

	"github.com/sivchari/golance/internal/typecheck"
)

// checkUnit type-checks files as key's unit. An external test unit also sees
// what its subject's in-package test files declare (see
// typecheck.CheckExternalTest).
func (e *Engine) checkUnit(key unitKey, fset *token.FileSet, files []*ast.File, pkgPath string, imp types.ImporterFrom, opts ...typecheck.Option) (*types.Package, *types.Info, []types.Error) {
	if key.variant != variantExternalTest {
		return typecheck.CheckPackage(fset, files, pkgPath, imp, opts...)
	}
	return typecheck.CheckExternalTest(fset, files, pkgPath, imp, func() (typecheck.Subject, bool) {
		return e.subject(key.dir, fset)
	}, opts...)
}

// subject parses dir's base package, test files included, into fset.
func (e *Engine) subject(dir string, fset *token.FileSet) (typecheck.Subject, bool) {
	key := unitKey{dir: dir, variant: variantBase}
	e.mu.Lock()
	pi, ok := e.dirs[key]
	e.mu.Unlock()
	if !ok {
		var err error
		if pi, err = e.resolvePackage(key); err != nil {
			return typecheck.Subject{}, false
		}
	}
	src, err := e.readUnit(pi, dir)
	if err != nil {
		return typecheck.Subject{}, false
	}
	s := typecheck.Subject{Path: pi.pkgPath}
	for _, file := range src.files {
		// A parse error here is reported by the base unit's own check.
		f, _ := parser.ParseFile(fset, file.path, file.data, parser.ParseComments|parser.AllErrors|parser.SkipObjectResolution)
		if f != nil {
			s.Files = append(s.Files, f)
		}
	}
	for _, f := range s.Files {
		if strings.HasSuffix(fset.Position(f.Package).Filename, "_test.go") {
			s.TestFiles = append(s.TestFiles, f)
		}
	}
	return s, true
}
