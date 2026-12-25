package check

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"

	"github.com/sivchari/golance/internal/typecheck"
)

// SourceGoList is the source, as gopls names it, of a diagnostic restating
// what the go command says about an import.
const SourceGoList = "go list"

// ImportProblem tells why a unit cannot use one of its imports.
type ImportProblem struct {
	// Reason follows "could not import <path>" in the error.
	Reason string
	// Detail, if set, is a second error spanning the whole import spec,
	// naming DetailSource.
	Detail       string
	DetailSource string
	// Pending marks an import being looked up: nothing is reported about it.
	Pending bool
}

// importNote is a diagnostic about an import spec that go/types does not report.
type importNote struct {
	pos, end token.Pos
	msg      string
	source   string
}

// guardImporter answers the imports that have a problem itself, without
// resolving them, and keeps the internals of any other failure out of the
// diagnostics.
type guardImporter struct {
	base     types.ImporterFrom
	problems map[string]ImportProblem
	failed   func(path string, err error)
}

// guard wraps imp, keeping it a typecheck.Rebaser if it is one.
func guard(imp types.ImporterFrom, problems map[string]ImportProblem, failed func(string, error)) types.ImporterFrom {
	if len(problems) == 0 && failed == nil {
		return imp
	}
	g := guardImporter{base: imp, problems: problems, failed: failed}
	if r, ok := imp.(typecheck.Rebaser); ok {
		return guardRebaser{guardImporter: g, rebaser: r}
	}
	return g
}

// Import implements types.Importer.
func (g guardImporter) Import(path string) (*types.Package, error) {
	return g.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (g guardImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if p, ok := g.problems[path]; ok {
		return nil, errors.New(p.Reason)
	}
	pkg, err := g.base.ImportFrom(path, dir, mode)
	if err != nil && g.failed != nil {
		g.failed(path, err)
		return nil, fmt.Errorf("no package data for import %q", path)
	}
	return pkg, err
}

// guardRebaser is a guardImporter over a typecheck.Rebaser.
type guardRebaser struct {
	guardImporter
	rebaser typecheck.Rebaser
}

// With implements typecheck.Rebaser.
func (g guardRebaser) With(pkg *types.Package) types.ImporterFrom {
	rebased := g.guardImporter
	rebased.base = g.rebaser.With(pkg)
	return rebased
}

// usableImports returns those of paths without a problem.
func usableImports(paths []string, problems map[string]ImportProblem) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		_, broken := problems[path]
		return broken
	})
}

// applyImportProblems drops from errs what go/types says about pending
// imports and returns the notes the other problems add, and whether any
// import is pending.
func applyImportProblems(files []*ast.File, errs []types.Error, problems map[string]ImportProblem) (kept []types.Error, notes []importNote, pending bool) {
	if len(problems) == 0 {
		return errs, nil, false
	}
	var looked []*ast.ImportSpec
	for _, f := range files {
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			switch p, ok := problems[path]; {
			case !ok:
			case p.Pending:
				looked = append(looked, spec)
			case p.Detail != "":
				notes = append(notes, importNote{pos: spec.Pos(), end: spec.End(), msg: p.Detail, source: p.DetailSource})
			}
		}
	}
	if len(looked) == 0 {
		return errs, notes, false
	}
	kept = slices.DeleteFunc(slices.Clone(errs), func(e types.Error) bool {
		return slices.ContainsFunc(looked, func(spec *ast.ImportSpec) bool {
			return spec.Pos() <= e.Pos && e.Pos < spec.End()
		})
	})
	return kept, notes, true
}
