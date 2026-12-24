package index

import (
	"go/token"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// subjectOf returns the package pkg tests and that package's in-package test
// files, if pkg is an external test package of a workspace package.
func subjectOf(snap *graph.Snapshot, pkg *graph.Package, reader FileReader) (*graph.Package, []string) {
	if !isExternalTestOfRoot(snap, pkg) {
		return nil, nil
	}
	base := snap.Packages[pkg.ForTest]
	return base, testFilesInPackage(base, reader)
}

// keyFiles returns every file pkg's facts depend on the text of: its own
// and, for an external test package, its subject's in-package test files,
// which no export hash covers.
func keyFiles(snap *graph.Snapshot, pkg *graph.Package, testFiles []string, reader FileReader) []string {
	files := effectiveGoFiles(pkg.GoFiles, testFiles)
	_, subjectTests := subjectOf(snap, pkg, reader)
	return effectiveGoFiles(files, subjectTests)
}

// subjectLoader returns the typecheck.CheckExternalTest subject of pkg, nil
// if pkg has none.
func subjectLoader(fset *token.FileSet, snap *graph.Snapshot, pkg *graph.Package, reader FileReader) func() (typecheck.Subject, bool) {
	base, tests := subjectOf(snap, pkg, reader)
	if len(tests) == 0 {
		return nil
	}
	return func() (typecheck.Subject, bool) {
		files, _, _ := parseGoFiles(fset, base.GoFiles, reader)
		testASTs, _, _ := parseGoFiles(fset, tests, reader)
		return typecheck.Subject{Path: base.ImportPath, Files: append(files, testASTs...), TestFiles: testASTs}, true
	}
}
