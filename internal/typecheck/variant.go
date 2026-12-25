package typecheck

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

// A Rebaser is an importer that can be made to answer one import path with a
// given package.
type Rebaser interface {
	types.ImporterFrom
	// With returns an importer that answers pkg for pkg's path, and under
	// which the packages importing that path agree with pkg on its types.
	With(pkg *types.Package) types.ImporterFrom
}

// With implements [Rebaser]. The result shares everything imp has decoded
// except pkg's path and the packages importing it, which are decoded again,
// against pkg, on demand; imp is left unchanged.
func (imp *Importer) With(pkg *types.Package) types.ImporterFrom {
	cache := imp.cache.rebased(pkg)
	return &Importer{fset: imp.fset, src: imp.src, fallback: imp.fallback, cache: cache}
}

// Read decodes data, the export data of path, as imp's own imports are.
func (imp *Importer) Read(data []byte, path string) (*types.Package, error) {
	if pkg, ok := imp.cacheGet(path); ok {
		return pkg, nil
	}
	return imp.decode(data, path, int64(len(data)))
}

// rebased returns a copy of c in which pkg stands for its path.
func (c *Cache) rebased(pkg *types.Package) *Cache {
	c.mu.Lock()
	defer c.mu.Unlock()
	stale := map[string]bool{pkg.Path(): true}
	next := NewCache()
	next.mu = c.mu
	for path, p := range c.pkgs {
		if stale[path] || (p.Complete() && embedsAny(p, stale)) {
			continue
		}
		// An incomplete placeholder stays: survivors may hold its types.
		next.pkgs[path] = p
		next.sizes[path] = c.sizes[path]
		next.bytes += c.sizes[path]
	}
	next.pkgs[pkg.Path()] = pkg
	return next
}

// Subject is the package an external test package tests, as that test sees
// it: built with its in-package test files.
type Subject struct {
	Path      string
	Files     []*ast.File // every file, TestFiles included
	TestFiles []*ast.File
}

// CheckExternalTest is CheckPackage for an external test package. Its subject
// is normally resolved like any import, from export data that leaves test
// files out; when that leaves errors and the test files declare something an
// importer could name (the export_test.go idiom), the subject is checked from
// source, into fset, and the package checked again against it. subject is
// only called then, and its second result is false if it cannot be loaded.
func CheckExternalTest(fset *token.FileSet, files []*ast.File, pkgPath string, imp types.ImporterFrom, subject func() (Subject, bool)) (*types.Package, *types.Info, []types.Error) {
	pkg, info, errs := CheckPackage(fset, files, pkgPath, imp)
	if len(errs) == 0 {
		return pkg, info, errs
	}
	rebaser, ok := imp.(Rebaser)
	if !ok {
		return pkg, info, errs
	}
	s, ok := subject()
	if !ok || !extendsAPI(s.TestFiles) {
		return pkg, info, errs
	}
	tested, _, _ := CheckPackage(fset, s.Files, s.Path, imp)
	if tested == nil {
		return pkg, info, errs
	}
	again, againInfo, againErrs := CheckPackage(fset, files, pkgPath, rebaser.With(tested))
	if again == nil || len(againErrs) >= len(errs) {
		return pkg, info, errs
	}
	return again, againInfo, againErrs
}

// extendsAPI reports whether in-package test files add anything an importer
// could name: an exported declaration other than a test function.
func extendsAPI(files []*ast.File) bool {
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name.IsExported() && (d.Recv != nil || !isTestFuncName(d.Name.Name)) {
					return true
				}
			case *ast.GenDecl:
				if declaresExported(d) {
					return true
				}
			}
		}
	}
	return false
}

func declaresExported(d *ast.GenDecl) bool {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name.IsExported() {
				return true
			}
		case *ast.ValueSpec:
			for _, name := range s.Names {
				if name.IsExported() {
					return true
				}
			}
		}
	}
	return false
}

func isTestFuncName(name string) bool {
	for _, prefix := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
