package check

import (
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"time"

	"github.com/sivchari/golance/internal/typecheck"
)

// CheckedPackage is the result of type-checking one package: its parsed
// files, resolved *types.Package and *types.Info, and every parse/type
// error encountered along the way. Callers outside this package obtain one
// only through Engine.Get and read it through the accessor methods below.
type CheckedPackage struct {
	pkgPath string
	dir     string
	// excludedFile is the file this package was checked for, when build
	// constraints exclude it from the package of its directory.
	excludedFile string

	fset  *token.FileSet
	files []*ast.File
	// clauseless are the files reported on for their syntax errors only, their
	// package clause not parsing; files does not have them.
	clauseless []string
	pkg        *types.Package
	info       *types.Info
	// declared is nil for a package no Engine checked.
	declared *typecheck.Declarations

	parseErrs scanner.ErrorList
	typeErrs  []types.Error

	// partial is set when the importer left an import unresolved for now,
	// which any of typeErrs may follow from.
	partial bool
	// notes are the diagnostics about import specs that are not among
	// typeErrs.
	notes []importNote
	// pending is set while an import is being looked up, and what depends on
	// it is left unchecked.
	pending bool

	// texts holds the exact source bytes each of files was parsed from,
	// keyed by path — the same content contentHash hashed and go/types
	// checked against. See FileText.
	texts map[string][]byte

	contentHash string
	gen         uint64 // the unit's generation this check read its content at, see nextGen
	builtAt     time.Time
	depSeq      uint64 // the unit's dirState.depSeq as of gen
	// fileOnly marks a file check, see FileOnly. uses is what the bodies it
	// left out refer to, nil if that is not known.
	fileOnly bool
	uses     *useTally
}

// FileOnly reports whether only the function bodies of the file it was asked
// about were type-checked. Its information about that file and about the
// declarations of the package is that of the unit's check; it has none about
// the bodies of other files, and its errors for those files are not those of
// the unit's check.
func (cp *CheckedPackage) FileOnly() bool { return cp.fileOnly }

// UsesElsewhere returns how often obj is referred to by the function bodies
// cp did not type-check, those cp.Info() does not count: none for a check of
// the whole unit. ok is false if cp cannot tell.
func (cp *CheckedPackage) UsesElsewhere(obj types.Object) (n int, ok bool) {
	switch {
	case !cp.fileOnly || obj.Pkg() == nil:
		return 0, true
	case cp.uses == nil || instantiated(obj):
		return 0, false
	case obj.Pkg() != cp.pkg:
		return cp.uses.imported[obj], true
	}
	at, placed := (&placer{cp: cp, bodies: make(map[string][]span)}).place(obj)
	if !placed {
		return 0, true
	}
	return cp.uses.own[at], true
}

// Partial reports whether cp was checked without a dependency that will be
// there later, so that its type errors and information cannot be relied on.
func (cp *CheckedPackage) Partial() bool { return cp.partial }

// PkgPath returns the package's import path.
func (cp *CheckedPackage) PkgPath() string { return cp.pkgPath }

// Dir returns the package's directory.
func (cp *CheckedPackage) Dir() string { return cp.dir }

// FileSet returns the token.FileSet Files and Package positions are
// resolved against.
func (cp *CheckedPackage) FileSet() *token.FileSet { return cp.fset }

// SyntaxError reports whether path, one of cp's files, fails to parse. known
// is false for a package no Engine read, which records no parse errors.
func (cp *CheckedPackage) SyntaxError(path string) (broken, known bool) {
	if cp.contentHash == "" {
		return false, false
	}
	return slices.ContainsFunc(cp.parseErrs, func(err *scanner.Error) bool { return err.Pos.Filename == path }), true
}

// Files returns the package's parsed files, in the order they were checked.
// A file with syntax errors is still present, as a partial AST.
func (cp *CheckedPackage) Files() []*ast.File { return cp.files }

// Package returns the checked *types.Package. It may be incomplete if
// TypeErrors is non-empty.
func (cp *CheckedPackage) Package() *types.Package { return cp.pkg }

// Sound reports whether cp has no error that can hide what an identifier
// means: no parse error, and no type error but unused variables and imports.
func (cp *CheckedPackage) Sound() bool {
	return len(cp.parseErrs) == 0 && !slices.ContainsFunc(cp.typeErrs, func(e types.Error) bool { return !e.Soft })
}

// Info returns the *types.Info populated by the check (Defs, Uses,
// Selections, Types, Scopes, Instances, Implicits).
func (cp *CheckedPackage) Info() *types.Info { return cp.info }

// Declared returns the object declaring obj, which differs from it only for a
// field or method reached through another package's type, see
// typecheck.Declarations. A caller that identifies, places or documents what
// an identifier names asks for this object.
func (cp *CheckedPackage) Declared(obj types.Object) types.Object {
	if cp.declared == nil {
		return obj
	}
	return cp.declared.Object(obj)
}

// ImportedPosition returns the file and line export data records for obj, an
// object of an imported package. ok is false if it does not tell.
func (cp *CheckedPackage) ImportedPosition(obj types.Object) (token.Position, bool) {
	if cp.declared == nil {
		return token.Position{}, false
	}
	return cp.declared.Position(obj)
}

// TypeErrors returns the errors go/types reported in files without a syntax
// error, those Diagnostics reports, in its order. The caller must not modify
// them.
func (cp *CheckedPackage) TypeErrors() []types.Error {
	if len(cp.parseErrs) == 0 {
		return cp.typeErrs
	}
	unparsed := make(map[string]bool, len(cp.parseErrs))
	for _, e := range cp.parseErrs {
		unparsed[e.Pos.Filename] = true
	}
	return slices.DeleteFunc(slices.Clone(cp.typeErrs), func(e types.Error) bool {
		return unparsed[cp.fset.Position(e.Pos).Filename]
	})
}

// FromSource builds a CheckedPackage from an already source-type-checked,
// non-workspace package (internal/depcheck.Provider's real-source pipeline)
// rather than running Engine's own recheck: the unification point for a
// file opened INSIDE a dependency whose directory the import graph already
// knows (see internal/depcheck's package doc and Engine's own doc for why
// Engine's ad-hoc pipeline stays reserved for directories the graph does
// not). files/pkg/info/fset are exactly what depcheck already produced (no
// separate parse or type-check happens here); texts is read directly by the
// caller (module-cache/GOROOT files are immutable, but a caller may still
// have one open with unsaved overlay edits) since depcheck's own
// CheckedPackage carries no text cache of its own. There is no parse/type
// error list to populate (depcheck's own check runs best-effort, discarding
// individual type errors — see its doc) and no contentHash: this
// CheckedPackage is never entered into Engine's own cache or its
// content-hash-keyed staleness check, so both are left at their zero value.
func FromSource(pkgPath, dir string, fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info, texts map[string][]byte) *CheckedPackage {
	return &CheckedPackage{
		pkgPath: pkgPath,
		dir:     dir,
		fset:    fset,
		files:   files,
		pkg:     pkg,
		info:    info,
		texts:   texts,
		builtAt: time.Now(),
	}
}

// FileText returns the exact source bytes cp was checked against for path,
// and whether path was one of the files checked. Unlike re-reading the
// overlay after the fact, this is guaranteed to match what Files and
// FileSet's positions were resolved against: a caller deriving byte
// offsets from an LSP position (or otherwise needing file content
// consistent with cp) should use this instead of its own separate overlay
// read, which could race a concurrent edit and disagree with cp.
func (cp *CheckedPackage) FileText(path string) ([]byte, bool) {
	text, ok := cp.texts[path]
	return text, ok
}

// Result is a publishable summary of a CheckedPackage, delivered to
// Options.OnResult after a successful recheck.
type Result struct {
	PkgPath string
	Dir     string
	// Files lists every file cp was actually checked against — not just the
	// ones in Diags. A directory can now hold two independent units (its
	// base package and, separately, its external "_test" package — see
	// internal/check's unitKey), each publishing its own Result for the
	// same Dir with disjoint file sets, so a caller that clears a
	// no-longer-diagnosed file's diagnostics on this Result's behalf needs
	// to know which files it is actually authoritative for, rather than
	// assuming (as a single-unit-per-directory caller safely could before)
	// that it speaks for every open file in Dir.
	Files   []string
	Diags   []Diag
	BuiltAt time.Time
	// Partial is CheckedPackage.Partial of the package these describe.
	Partial bool
	// Subset is set when Files are only some of the unit's: the ones just
	// edited, published ahead of the rest. What was published for the other
	// files stands.
	Subset bool
	// Pending is set while an import of the package is being looked up.
	Pending bool
}

// newResult builds a Result from cp and its diagnostics.
func newResult(cp *CheckedPackage, diags []Diag) *Result {
	files := slices.Clone(cp.clauseless)
	for _, f := range cp.files {
		if tf := cp.fset.File(f.Pos()); tf != nil {
			files = append(files, tf.Name())
		}
	}
	return &Result{
		PkgPath: cp.pkgPath,
		Dir:     cp.dir,
		Files:   files,
		Diags:   diags,
		BuiltAt: cp.builtAt,
		Partial: cp.partial,
		Pending: cp.pending,
	}
}
