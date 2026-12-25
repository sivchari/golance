package check

import (
	"fmt"
	"go/ast"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/graph"
)

const (
	mainPackage  = "main"
	internalElem = "internal"
	// invalidInternal is why type checking refuses an internal package.
	invalidInternal = "invalid use of internal package"
)

// RuleProblem reports an import of a package that exists but that importer may
// not import. The go command and type checking each have their own say, as in
// gopls: only the latter leaves the import unresolved.
func RuleProblem(snap *graph.Snapshot, importer, path string, imported *graph.Package) (ImportProblem, bool) {
	var p ImportProblem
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
		p.Reason = fmt.Sprintf("%s %q", invalidInternal, path)
	}
	if p.Detail != "" {
		p.DetailSource, p.DetailAtStart = SourceGoList, true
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

// RuleProblems returns what [RuleProblem] finds among paths, imports of
// importer, by path, and nil if it finds nothing.
func RuleProblems(snap *graph.Snapshot, importer string, paths []string) map[string]ImportProblem {
	var problems map[string]ImportProblem
	for _, path := range paths {
		node, ok := snap.Package(path)
		if !ok || len(node.GoFiles) == 0 {
			continue
		}
		p, ok := RuleProblem(snap, importer, path, node)
		if !ok {
			continue
		}
		if problems == nil {
			problems = make(map[string]ImportProblem)
		}
		problems[path] = p
	}
	return problems
}

// ImportPaths returns the paths files import that have a package to resolve.
func ImportPaths(files []*ast.File) []string { return importPaths(files) }

// Guard returns imp with the imports that have one of problems answered as a
// check told of them answers them.
func Guard(imp types.ImporterFrom, problems map[string]ImportProblem) types.ImporterFrom {
	return guard(imp, problems, nil)
}

// refusedByRule reports whether msg, a type error's, is that of an import a
// rule refuses: unlike any other unresolved one it leaves no doubt about the
// other errors of the check, which knows what it left out.
func refusedByRule(msg string) bool {
	return strings.HasPrefix(msg, "could not import ") && strings.Contains(msg, "("+invalidInternal+" ")
}
