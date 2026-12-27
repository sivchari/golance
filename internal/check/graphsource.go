package check

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
)

// adhocPkgPathPrefix marks a pkgInfo.pkgPath synthesized by
// PackageForFile's ad-hoc fallback rather than resolved from the import
// graph, so downstream code that cares (currently nothing does; see
// PackageForFile's doc) can recognize it. It can never collide with a real
// Go import path, which is not URL-scheme-shaped.
const adhocPkgPathPrefix = "adhoc:"

// Unlisted reports whether pkgPath is one made up for the files of a
// directory the import graph has no package for.
func Unlisted(pkgPath string) bool { return strings.HasPrefix(pkgPath, adhocPkgPathPrefix) }

// externalTestPkgPathMarker marks a pkgInfo.pkgPath synthesized by
// PackageForFile's external "_test" package detection: the suffix is
// appended to the base package's own real pkgPath, so Engine (via
// externalTestVariant) can recover which base package a given external
// test unit belongs to, and everything else (the facts index, xref, any
// lookup keyed by ws.snap.Packages) simply never finds a match for it — the
// same "excluded by construction, not by an explicit guard" property
// adhocPkgPathPrefix documents. " [external_test]" mirrors go/packages' own
// convention for a synthesized test-variant package ID (e.g. "p [p.test]")
// and can never collide with a real Go import path: neither a space nor
// square brackets are legal import path characters.
const externalTestPkgPathMarker = " [external_test]"

// externalTestVariant reports whether pkgPath was synthesized by
// PackageForFile's external test detection (see externalTestPkgPathMarker),
// and if so returns the base package's own real pkgPath it was derived
// from.
func externalTestVariant(pkgPath string) (basePkgPath string, ok bool) {
	return strings.CutSuffix(pkgPath, externalTestPkgPathMarker)
}

// ImportPath returns the path a user knows the package pkgPath by: an
// external test package checked under a path of golance's own is shown as
// gopls shows it, with the "_test" suffix.
func ImportPath(pkgPath string) string {
	if base, ok := externalTestVariant(pkgPath); ok {
		return base + "_test"
	}
	return pkgPath
}

// GraphSource adapts a *graph.Snapshot into a SnapshotSource.
type GraphSource struct {
	reader overlay.FileReader
	snap   atomic.Pointer[graph.Snapshot]
}

// NewGraphSource returns a SnapshotSource backed by snap. reader is used
// only by PackageForFile's ad-hoc and external-test fallbacks (see their
// docs), to read the package clause of a file that snap does not itself
// resolve.
func NewGraphSource(snap *graph.Snapshot, reader overlay.FileReader) *GraphSource {
	g := &GraphSource{reader: reader}
	g.snap.Store(snap)
	return g
}

// Retarget makes PackageForFile and the other lookups resolve against snap
// from now on. A call already in flight sees one snapshot throughout.
func (g *GraphSource) Retarget(snap *graph.Snapshot) {
	g.snap.Store(snap)
}

// DeclaringPath is graph.Snapshot.DeclaringPath of the snapshot g resolves
// against now.
func (g *GraphSource) DeclaringPath(from, filename string) string {
	return g.snap.Load().DeclaringPath(from, filename)
}

// PackageForFile implements SnapshotSource. If path is not itself a known
// Go file, it first falls back to matching path's directory against a
// known package's Dir — covering an unsaved new file that a graph reload
// has not picked up yet, so it still joins its directory's package rather
// than getting no language features until saved. Within that directory
// fallback, a *_test.go file whose own package clause names the directory's
// package plus "_test" (the external test package Go itself only allows in
// a *_test.go-named file) resolves to a distinct unit instead of joining
// the base package: see externalTestPkgPathFor. If the directory fallback
// misses entirely — path's directory is not any known package's Dir
// either, e.g. a testdata/ fixture, a standalone script, or a GOROOT file
// opened after a stdlib jump — it falls back once more to synthesizing an
// ad-hoc pkgInfo from path itself: pkgPath is adhocPkgPathPrefix plus
// path's directory (a value that can never collide with a real import path
// and that no known package's Dir maps to, so it never collides with a
// real pkgPath either), dir is path's directory, and goFiles is left empty
// since no sibling is known ahead of time — Engine.resolveFiles's
// canonicalPackageName falls back to scanning the directory's own package
// clauses for that case already. This third fallback still returns
// ok=false if path is neither a readable Go file nor has a parseable package
// clause, so a non-Go file continues to get no language features.
func (g *GraphSource) PackageForFile(path string) (pkgPath, dir string, goFiles []string, ok bool) {
	snap := g.snap.Load()
	if pp, pkg, ok := g.excludedPackageForFile(snap, path); ok {
		return ExcludedPkgPath(pp, path), pkg.Dir, pkg.GoFiles, true
	}
	// A file of an external test package goes by its package clause, below,
	// as one not saved yet does.
	pp := snap.PackageOfFile(path)
	if pkg, ok := snap.Package(pp); ok && pkg.ForTest == "" {
		return pp, pkg.Dir, pkg.GoFiles, true
	}
	pp = snap.PackageOfDir(filepath.Dir(path))
	pkg, ok := snap.Package(pp)
	if !ok {
		return g.adhocPackageForFile(path)
	}
	if extPkgPath, extOK := g.externalTestPkgPathFor(path, pkg); extOK {
		return extPkgPath, pkg.Dir, nil, true
	}
	return pp, pkg.Dir, pkg.GoFiles, true
}

// excludedPackageForFile returns the package of path's directory if path is a
// Go file build constraints exclude from it.
func (g *GraphSource) excludedPackageForFile(snap *graph.Snapshot, path string) (string, *graph.Package, bool) {
	if !strings.HasSuffix(path, ".go") || g.reader == nil {
		return "", nil, false
	}
	pp := snap.PackageOfDir(filepath.Dir(path))
	pkg, ok := snap.Package(pp)
	if !ok || !pkg.Excluded(path, g.reader.ReadFile, g.isOpen(path)) {
		return "", nil, false
	}
	return pp, pkg, true
}

// isOpen reports whether path is open in the editor, per the reader.
func (g *GraphSource) isOpen(path string) bool {
	oc, ok := g.reader.(openChecker)
	return ok && oc.IsOpen(path)
}

// FileExcluded reports whether build constraints exclude path from its
// directory's package (see graph.Package.Excluded).
func (g *GraphSource) FileExcluded(path string, read func(string) ([]byte, error), edited bool) bool {
	pkg, ok := g.packageOfDir(filepath.Dir(path))
	return ok && pkg.Excluded(path, read, edited)
}

// FileExcludedAt reports whether build constraints exclude path from its
// directory's package (see graph.Package.ExcludedAt).
func (g *GraphSource) FileExcludedAt(path string, modTime time.Time, read func(string) ([]byte, error)) bool {
	pkg, ok := g.packageOfDir(filepath.Dir(path))
	return ok && pkg.ExcludedAt(path, modTime, read)
}

// BuiltWith returns a predicate admitting the files built together with the
// excluded file at path, under a configuration that admits path.
func (g *GraphSource) BuiltWith(path string, read func(string) ([]byte, error)) (func(string) bool, bool) {
	pkg, ok := g.packageOfDir(filepath.Dir(path))
	if !ok {
		return nil, false
	}
	ctx, ok := pkg.SatisfyingContext(path, read)
	if !ok {
		return nil, false
	}
	return func(f string) bool { return graph.Matches(ctx, f, read) }, true
}

// packageOfDir returns the package whose directory is dir.
func (g *GraphSource) packageOfDir(dir string) (*graph.Package, bool) {
	snap := g.snap.Load()
	return snap.Package(snap.PackageOfDir(dir))
}

// externalTestPkgPathFor reports whether path — already known, via the
// directory fallback, to sit in pkg's directory without being one of pkg's
// own GoFiles — declares pkg's external "_test"-suffixed test package, and
// if so returns the synthesized pkgPath identifying that as its own Engine
// unit (see externalTestPkgPathMarker).
//
// The *_test.go name check runs first, before reading and parsing path's
// package clause: it is the only file name Go itself allows a
// "_test"-suffixed package clause in, so for every other file (an ordinary
// same-package sibling, or a brand-new unsaved file — the common case the
// directory fallback also serves, see PackageForFile's Phase 1 doc) it
// skips the read entirely instead of paying for one on every call just to
// find out the clause could not have matched anyway.
func (g *GraphSource) externalTestPkgPathFor(path string, pkg *graph.Package) (string, bool) {
	if !strings.HasSuffix(path, "_test.go") {
		return "", false
	}
	name, ok := g.packageClauseName(path)
	// Only a "_test" clause makes the base package's name matter, which
	// takes reading another file.
	if !ok || !strings.HasSuffix(name, "_test") {
		return "", false
	}
	baseName, ok := g.basePackageName(pkg)
	if !ok || name != baseName+"_test" {
		return "", false
	}
	return pkg.ImportPath + externalTestPkgPathMarker, true
}

// basePackageName reads pkg's own declared Go package name, from the first
// of its GoFiles g.reader can still read and parse a package clause from, so
// that an unsaved rename is honored. For a directory holding only test files
// it is the name the graph reported. ok is false if neither yields one.
func (g *GraphSource) basePackageName(pkg *graph.Package) (string, bool) {
	for _, f := range pkg.GoFiles {
		if name, ok := g.packageClauseName(f); ok {
			return name, true
		}
	}
	if len(pkg.GoFiles) == 0 && pkg.Name != "" {
		return pkg.Name, true
	}
	return "", false
}

// packageClauseName reads path's package clause without parsing the rest of
// the file, via g.reader (overlay-aware). ok is false if reader is nil, or
// path cannot be read, or has no parseable package clause.
func (g *GraphSource) packageClauseName(path string) (string, bool) {
	if g.reader == nil {
		return "", false
	}
	src, err := g.reader.ReadFile(path)
	if err != nil {
		return "", false
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.PackageClauseOnly)
	if err != nil || f == nil {
		return "", false
	}
	return f.Name.Name, true
}

// readableGoFile reports whether path names a Go file that can be read.
func (g *GraphSource) readableGoFile(path string) bool {
	if g.reader == nil || !strings.HasSuffix(path, ".go") {
		return false
	}
	_, err := g.reader.ReadFile(path)
	return err == nil
}

// PackageDir implements SnapshotSource: it resolves pkgPath directly, by
// import path, rather than PackageForFile's by-file lookup — used to
// resolve a package another root package imports (see Engine.GetPackage)
// without needing any of its files' paths first.
func (g *GraphSource) PackageDir(pkgPath string) (dir string, goFiles []string, ok bool) {
	pkg, ok := g.snap.Load().Package(pkgPath)
	if !ok {
		return "", nil, false
	}
	return pkg.Dir, pkg.GoFiles, true
}

// IsRoot implements SnapshotSource, reporting whether pkgPath is one of the
// snapshot's Root (workspace) packages.
func (g *GraphSource) IsRoot(pkgPath string) bool {
	pkg, ok := g.snap.Load().Package(pkgPath)
	return ok && pkg.Root
}

// Snapshot returns g's current *graph.Snapshot — whatever NewGraphSource or
// the most recent Retarget installed. Used by a caller that needs more of a
// package's graph data than PackageForFile/PackageDir/IsRoot expose (e.g.
// internal/server's rootExportSource, which calls index.PackageChanged
// against it) without duplicating GraphSource's own retargetable snapshot
// pointer.
func (g *GraphSource) Snapshot() *graph.Snapshot {
	return g.snap.Load()
}

// adhocPackageForFile is PackageForFile's final fallback; see its doc.
func (g *GraphSource) adhocPackageForFile(path string) (pkgPath, dir string, goFiles []string, ok bool) {
	// A Go file whose package clause does not parse has a unit too, which
	// reports why.
	if _, ok := g.packageClauseName(path); !ok && !g.readableGoFile(path) {
		return "", "", nil, false
	}
	dir = filepath.Dir(path)
	return adhocPkgPathPrefix + dir, dir, nil, true
}
