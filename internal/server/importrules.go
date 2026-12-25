package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
)

const internalElem = "internal"

// ruleProblem reports an import of a package that exists but that importer may
// not import. The go command and type checking each have their own say, as in
// gopls: only the latter leaves the import unresolved.
func ruleProblem(snap *graph.Snapshot, importer, path string, imported *graph.Package) (check.ImportProblem, bool) {
	var p check.ImportProblem
	// An external test is, to these rules, the package it tests. What follows
	// a space in importer tells such units apart.
	from, _, _ := strings.Cut(importer, " ")
	from = strings.TrimSuffix(from, "_test")
	switch {
	case imported.Name == mainPackage && from != path:
		p.Detail = fmt.Sprintf("import %q is a program, not an importable package", path)
	case !internalAllowed(snap, from, imported, path):
		p.Detail = fmt.Sprintf("use of internal package %s not allowed", path)
	}
	// gopls's rule, which knows an internal directory only with packages
	// below it: the standard library's own "internal/..." passes it.
	if i := strings.LastIndex(path, "/"+internalElem+"/"); i >= 0 && !strings.HasPrefix(from, path[:i]) {
		p.Reason = fmt.Sprintf("invalid use of internal package %q", path)
	}
	if p.Detail != "" {
		p.DetailSource, p.DetailAtStart = check.SourceGoList, true
	}
	return p, p.Detail != "" || p.Reason != ""
}

// internalAllowed reports whether the go command lets from import path, which
// only the tree rooted at the parent of its last internal element may.
func internalAllowed(snap *graph.Snapshot, from string, imported *graph.Package, path string) bool {
	elems := strings.Split(path, "/")
	last := -1
	for i, e := range slices.Backward(elems) {
		if e == internalElem {
			last = i
			break
		}
	}
	switch {
	case last < 0:
		return true
	case last > 0:
		parent := strings.Join(elems[:last], "/")
		return from == parent || strings.HasPrefix(from, parent+"/")
	}
	// The standard library's own: its tree has no import path, only a
	// directory.
	importer, ok := snap.Package(from)
	if !ok {
		return false
	}
	root := imported.Dir
	for range elems {
		root = filepath.Dir(root)
	}
	return graph.Within(root, importer.Dir)
}
