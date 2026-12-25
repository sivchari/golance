package check

import (
	"path/filepath"
	"strings"
)

// excludedPkgPathMarker separates a base package path from the file in a
// pkgPath synthesized for a file build constraints exclude. Such a file is
// checked as its own unit, so it gets language features without its
// declarations joining the package. Neither a space nor a bracket is legal in
// an import path.
const excludedPkgPathMarker = " [excluded:"

// ExcludedPkgPath returns the path of the unit of its own that file, which
// build constraints keep out of the package at basePkgPath, is checked as.
// Engine.GetPackage takes it.
func ExcludedPkgPath(basePkgPath, file string) string {
	return basePkgPath + excludedPkgPathMarker + file + "]"
}

// excludedVariant reports whether pkgPath was synthesized by ExcludedPkgPath,
// and if so returns its parts.
func excludedVariant(pkgPath string) (basePkgPath, file string, ok bool) {
	basePkgPath, file, ok = strings.Cut(pkgPath, excludedPkgPathMarker)
	if !ok {
		return "", "", false
	}
	return basePkgPath, strings.TrimSuffix(file, "]"), true
}

// constraintSource is an optional capability of a SnapshotSource that knows
// the build configuration the packages were loaded under.
type constraintSource interface {
	// FileExcluded reports whether build constraints exclude path from its
	// directory's package. edited says read may differ from what is on disk.
	FileExcluded(path string, read func(string) ([]byte, error), edited bool) bool
	// BuiltWith returns a predicate admitting the files built together with
	// the excluded file at path, under a configuration that admits path. ok
	// is false if no configuration does.
	BuiltWith(path string, read func(string) ([]byte, error)) (admit func(string) bool, ok bool)
}

// isEdited reports whether path's content may differ from what is on disk.
func (e *Engine) isEdited(path string) bool {
	oc, ok := e.reader.(openChecker)
	return ok && oc.IsOpen(path)
}

// fileExcluded reports whether build constraints keep path out of its
// directory's package.
func (e *Engine) fileExcluded(path string) bool {
	src, ok := e.snap.(constraintSource)
	return ok && src.FileExcluded(path, e.readFile, e.isEdited(path))
}

// excludedUnitFiles returns the files to check for the excluded file at
// path: path itself plus the candidates of its package that are built
// together with it, or, if nothing admits path, that are built at all.
func (e *Engine) excludedUnitFiles(path string, candidates []string) []string {
	name, ok := e.packageClauseName(path)
	if !ok {
		return []string{path}
	}
	admit := func(string) bool { return false }
	if src, has := e.snap.(constraintSource); has {
		if a, ok := src.BuiltWith(path, e.readFile); ok {
			admit = a
		} else {
			admit = func(f string) bool { return !e.fileExcluded(f) }
		}
	}
	files := make([]string, 0, len(candidates))
	for _, f := range candidates {
		if f == path {
			files = append(files, f)
			continue
		}
		if pn, ok := e.packageClauseName(f); ok && pn == name && admit(f) {
			files = append(files, f)
		}
	}
	return files
}

// excludedImportPath returns the package path an excluded file's unit is
// checked under: the base package's own, or, for a file of the external test
// package, a distinct one so that it can import the base.
func (e *Engine) excludedImportPath(basePkgPath, file string) string {
	if name, ok := e.packageClauseName(file); ok && strings.HasSuffix(name, "_test") && strings.HasSuffix(filepath.Base(file), "_test.go") {
		return basePkgPath + "_test"
	}
	return basePkgPath
}

// restrictToFile narrows r, the result of an excluded file's unit, to that
// file: the unit's other files belong to their own package, which reports on
// them. Only syntax errors are kept, since the unit's dependencies were loaded
// for a different configuration and type errors would not be trustworthy.
func restrictToFile(r *Result, cp *CheckedPackage, diags []Diag) {
	r.PkgPath = ExcludedPkgPath(cp.pkgPath, cp.excludedFile)
	r.Files = []string{cp.excludedFile}
	r.Diags = nil
	syntax := make(map[string]bool, len(cp.parseErrs))
	for _, err := range cp.parseErrs {
		syntax[err.Msg] = true
	}
	for _, d := range diags {
		if d.File == cp.excludedFile && syntax[d.Message] {
			r.Diags = append(r.Diags, d)
		}
	}
}
