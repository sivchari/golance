package check

import (
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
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
	// Texts holds the content the files were parsed from, by path.
	Texts map[string][]byte
}

// SourcePackage returns src as a CheckedPackage, so that [Diagnostics] reports
// for it exactly what it would for a package an Engine checked.
func SourcePackage(src *Source) *CheckedPackage {
	return &CheckedPackage{
		fset:      src.Fset,
		files:     src.Files,
		pkg:       src.Pkg,
		info:      src.Info,
		parseErrs: src.ParseErrs,
		typeErrs:  src.TypeErrs,
		texts:     src.Texts,
	}
}
