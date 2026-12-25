package check

import (
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// Source is what a type check made outside an [Engine] leaves for
// [Diagnostics].
type Source struct {
	Fset      *token.FileSet
	Files     []*ast.File
	Pkg       *types.Package
	Info      *types.Info
	ParseErrs scanner.ErrorList
	TypeErrs  []types.Error
	// Problems holds those of the files' imports TypeErrs were told of, see
	// [Guard].
	Problems map[string]ImportProblem
	// Texts holds the content the files were parsed from, by path.
	Texts map[string][]byte
}

// UnresolvedImport reports whether errs hold an import that did not resolve,
// after which none of the other type errors can be trusted. One an import rule
// refuses is not such.
func UnresolvedImport(errs []types.Error) bool {
	return slices.ContainsFunc(errs, func(e types.Error) bool {
		return strings.HasPrefix(e.Msg, "could not import ") && !refusedByRule(e.Msg)
	})
}

// UnresolvedImport is [UnresolvedImport] for cp's type errors.
func (cp *CheckedPackage) UnresolvedImport() bool { return UnresolvedImport(cp.typeErrs) }

// SourcePackage returns src as a CheckedPackage, so that [Diagnostics] reports
// for it exactly what it would for a package an Engine checked.
func SourcePackage(src *Source) *CheckedPackage {
	typeErrs, notes, _ := applyImportProblems(src.Files, src.TypeErrs, src.Problems)
	return &CheckedPackage{
		fset:      src.Fset,
		files:     src.Files,
		pkg:       src.Pkg,
		info:      src.Info,
		parseErrs: src.ParseErrs,
		typeErrs:  typeErrs,
		notes:     notes,
		texts:     src.Texts,
	}
}
