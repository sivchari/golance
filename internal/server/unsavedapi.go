package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// unsavedAPI tracks the open files that declare something other than what
// the facts index recorded for their package, so that its importers are
// checked against the editor's content instead of the index's export data.
// An edit inside a function body changes nothing they see, and leaves them on
// the export data, where every package agrees on the types they share.
//
// Content with syntax errors declares what the parser recovers from it, as in
// gopls: its importers report the names the errors hide as undefined.
type unsavedAPI struct {
	overlay *overlay.Overlay

	mu    sync.Mutex
	files map[string]*fileAPI
}

// fileAPI is one file's state in unsavedAPI: the fingerprint of the content
// the index holds, the one update last saw, and that of the open content, for
// the text hashing to textHash.
type fileAPI struct {
	indexed  [sha256.Size]byte
	reported [sha256.Size]byte

	textHash [sha256.Size]byte
	open     [sha256.Size]byte
}

func newUnsavedAPI(ov *overlay.Overlay) *unsavedAPI {
	return &unsavedAPI{overlay: ov, files: make(map[string]*fileAPI)}
}

// declaresForOthers reports whether the checks of other packages can see what
// path declares: its importers', or, for a _test.go file, that of the external
// test of its directory.
func declaresForOthers(path string) bool {
	return strings.HasSuffix(path, ".go")
}

// fileLocked returns path's state, taking its on-disk content as what the
// index holds when path is seen for the first time. Callers must hold u.mu.
func (u *unsavedAPI) fileLocked(path string) *fileAPI {
	f, ok := u.files[path]
	if !ok {
		indexed, _ := diskFingerprint(path)
		f = &fileAPI{indexed: indexed, reported: indexed, open: indexed}
		u.files[path] = f
	}
	return f
}

// currentLocked returns the fingerprint of path as the editor holds it, and
// whether it is open. Callers must hold u.mu.
func (u *unsavedAPI) currentLocked(path string, f *fileAPI) ([sha256.Size]byte, bool) {
	text, _, textHash, ok := u.overlay.Get(uri.File(path))
	if !ok {
		return f.indexed, false
	}
	if textHash != f.textHash {
		f.textHash = textHash
		f.open, _ = apiFingerprint(repairSelectors(text))
	}
	return f.open, true
}

// update records path's content after it was opened, changed or closed, and
// reports whether what it declares changed since the last call.
func (u *unsavedAPI) update(path string) bool {
	if u == nil || !declaresForOthers(path) {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	f := u.fileLocked(path)
	current, open := u.currentLocked(path, f)
	changed := current != f.reported
	f.reported = current
	if !open {
		delete(u.files, path)
	}
	return changed
}

// reindexed records that the index now holds path's saved content.
func (u *unsavedAPI) reindexed(path string) {
	if u == nil || !declaresForOthers(path) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if f, ok := u.files[path]; ok {
		if sum, ok := diskFingerprint(path); ok {
			f.indexed = sum
		}
	}
}

// reset forgets every file, for an index rebuilt from what is now on disk.
func (u *unsavedAPI) reset() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	clear(u.files)
}

// changed returns the open files that declare something other than the index
// recorded, sorted, and a signature of what they declare.
func (u *unsavedAPI) changed() (paths []string, sig [sha256.Size]byte) {
	if u == nil {
		return nil, sig
	}
	open := u.overlay.OpenFiles()
	slices.Sort(open)
	u.mu.Lock()
	defer u.mu.Unlock()
	h := sha256.New()
	for _, path := range open {
		if !declaresForOthers(path) {
			continue
		}
		f := u.fileLocked(path)
		current, _ := u.currentLocked(path, f)
		if current == f.indexed {
			continue
		}
		paths = append(paths, path)
		_, _ = io.WriteString(h, path)
		_, _ = h.Write(current[:])
	}
	h.Sum(sig[:0])
	return paths, sig
}

// diskFingerprint returns apiFingerprint of path's on-disk content, or the
// zero value and false if it cannot be read.
//
// The content is left unrepaired, as the index reads it: where repairSelectors
// recovers more than that, the difference has the importers checked from
// source.
func diskFingerprint(path string) (sum [sha256.Size]byte, ok bool) {
	src, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return sum, false
	}
	sum, _ = apiFingerprint(src)
	return sum, true
}

// repairSelectors returns src with "_" after every "." that a keyword follows,
// as is the case while a selector is being typed. The parser loses every
// declaration after such a selector, which gopls repairs the same way.
func repairSelectors(src []byte) []byte {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	var dots []int // the offsets to repair, ascending
	for dot := -1; ; {
		pos, tok, _ := s.Scan()
		if tok == token.EOF {
			break
		}
		if dot >= 0 && tok.IsKeyword() {
			dots = append(dots, dot)
		}
		dot = -1
		if tok == token.PERIOD {
			dot = file.Offset(pos) + 1
		}
	}
	if len(dots) == 0 {
		return src
	}
	out := make([]byte, 0, len(src)+len(dots))
	from := 0
	for _, to := range dots {
		out = append(append(out, src[from:to]...), '_')
		from = to
	}
	return append(out, src[from:]...)
}

// apiFingerprint hashes what src declares: its package clause and its
// declarations, without comments or function bodies. Two versions of a file
// with equal fingerprints look the same to the packages importing it. parsed
// is false if src has syntax errors, leaving sum to cover only what could be
// parsed.
func apiFingerprint(src []byte) (sum [sha256.Size]byte, parsed bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	h := sha256.New()
	if f != nil {
		tf := fset.File(f.FileStart)
		writeTokens(h, []byte("package "+f.Name.Name))
		for _, decl := range f.Decls {
			end := decl.End()
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				end = fn.Body.Lbrace
			}
			from, to := tf.Offset(decl.Pos()), tf.Offset(end)
			if from < 0 || to > len(src) || from > to {
				continue
			}
			writeTokens(h, src[from:to])
		}
	}
	h.Sum(sum[:0])
	return sum, err == nil
}

// writeTokens writes src's tokens to h, leaving out comments and layout.
func writeTokens(h hash.Hash, src []byte) {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", fset.Base(), len(src)), src, nil, 0)
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON {
			lit = ""
		}
		_, _ = io.WriteString(h, tok.String())
		_, _ = io.WriteString(h, lit)
		_, _ = h.Write([]byte{0})
	}
	_, _ = h.Write([]byte{1})
}

// sourcedView is the packages type-checked from the editor's content in one
// state: what the unsaved files declared, the graph snapshot and the decode
// cache their dependencies came from. They refer to each other, so they are
// reused or discarded together, and a check takes all of its packages from one
// view: two versions of a package would give it two identities of each type.
type sourcedView struct {
	sig   [sha256.Size]byte
	snap  *graph.Snapshot
	cache *typecheck.Cache
	// pkgs is guarded by engineImporter.mu.
	pkgs map[string]sourcedPackage
}

// sourcedPackage is one package of a sourcedView, with the files on disk it
// was derived from.
type sourcedPackage struct {
	stamps []fileStamp
	pkg    *types.Package
}

// changedOnDisk reports whether a file p was derived from is no longer what it
// read.
func (p sourcedPackage) changedOnDisk() bool {
	return slices.ContainsFunc(p.stamps, func(s fileStamp) bool { return !s.unchanged() })
}

// sourcedView returns the view of the state now describes: the current one if
// none of its packages' files changed on disk, and a new, empty one otherwise.
func (ei *engineImporter) sourcedView(now sourcedView) *sourcedView {
	ei.mu.Lock()
	view := ei.sourced
	var members []sourcedPackage
	if view != nil && view.sig == now.sig && view.snap == now.snap && view.cache == now.cache {
		members = slices.Collect(maps.Values(view.pkgs))
	} else {
		view = nil
	}
	ei.mu.Unlock()
	if view != nil && !slices.ContainsFunc(members, sourcedPackage.changedOnDisk) {
		return view
	}

	now.pkgs = make(map[string]sourcedPackage)
	ei.mu.Lock()
	defer ei.mu.Unlock()
	ei.sourced = &now
	return &now
}

// affected reports whether pkgPath declares, or imports directly or not a
// package that declares, something other than the index recorded, so that
// its export data there no longer describes it. sig identifies what the
// unsaved files declare.
func (ei *engineImporter) affected(pkgPath string) (sig [sha256.Size]byte, ok bool) {
	paths, sig := ei.unsaved.changed()
	if len(paths) == 0 {
		ei.mu.Lock()
		ei.sourced = nil
		ei.mu.Unlock()
		return sig, false
	}
	for _, path := range paths {
		changedPkg, _, goFiles, found := ei.graphSrc.PackageForFile(path)
		if found && ei.graphSrc.IsRoot(changedPkg) && slices.Contains(goFiles, path) && ei.closure(changedPkg)[pkgPath] {
			return sig, true
		}
	}
	return sig, false
}

// closure returns pkgPath and every package importing it, directly or not.
func (ei *engineImporter) closure(pkgPath string) map[string]bool {
	snap := ei.graphSrc.Snapshot()
	ei.mu.Lock()
	defer ei.mu.Unlock()
	if ei.closureSnap != snap {
		ei.closureSnap, ei.closures = snap, make(map[string]map[string]bool)
	}
	set, ok := ei.closures[pkgPath]
	if !ok {
		units := snap.ClosureUnits(pkgPath)
		set = make(map[string]bool, len(units))
		for _, p := range units {
			set[p] = true
		}
		ei.closures[pkgPath] = set
	}
	return set
}

// imports reports whether pkgPath imports target, directly or not, in the
// files built outside tests.
func imports(snap *graph.Snapshot, pkgPath, target string) bool {
	seen := make(map[string]bool)
	var walk func(string) bool
	walk = func(path string) bool {
		if seen[path] {
			return false
		}
		seen[path] = true
		pkg, ok := snap.Package(path)
		return ok && slices.ContainsFunc(pkg.Imports, func(imp string) bool { return imp == target || walk(imp) })
	}
	return walk(pkgPath)
}

// source returns what pkgPath declares in view, type-checking it from the
// editor's content first if view does not hold it yet, its imports resolved
// through imp.
func (ei *engineImporter) source(ctx context.Context, pkgPath string, view *sourcedView, imp types.ImporterFrom) (*types.Package, error) {
	ei.mu.Lock()
	memo, ok := view.pkgs[pkgPath]
	ei.mu.Unlock()
	if ok {
		return memo.pkg, nil
	}

	dir, _, ok := ei.graphSrc.PackageDir(pkgPath)
	if !ok {
		return nil, fmt.Errorf("server: %s is not a known package", pkgPath)
	}
	stamps, stamped := packageStamps(dir)
	pkg, err := ei.checkSource(ctx, pkgPath, imp)
	if err != nil {
		return nil, err
	}
	_, sig := ei.unsaved.changed()

	ei.mu.Lock()
	defer ei.mu.Unlock()
	if memo, ok := view.pkgs[pkgPath]; ok {
		return memo.pkg, nil
	}
	// The check asking keeps to this view, but no later one may: a package
	// read after a further edit, or not stamped, is not of the view's state.
	if (sig != view.sig || !stamped) && ei.sourced == view {
		ei.sourced = nil
	}
	view.pkgs[pkgPath] = sourcedPackage{stamps: stamps, pkg: pkg}
	return pkg, nil
}

// checkSource is source without the memo: it type-checks pkgPath's
// declarations from the editor's content, resolving its imports through imp.
func (ei *engineImporter) checkSource(ctx context.Context, pkgPath string, imp types.ImporterFrom) (*types.Package, error) {
	dir, goFiles, ok := ei.graphSrc.PackageDir(pkgPath)
	if !ok {
		return nil, fmt.Errorf("server: %s is not a known package", pkgPath)
	}
	fset := token.NewFileSet()
	asts := make([]*ast.File, 0, len(goFiles))
	for _, path := range goFiles {
		src, err := ei.rootExport.overlay.ReadFile(path)
		if err != nil {
			return nil, err
		}
		// A file whose package clause does not parse declares nothing.
		f, _ := parser.ParseFile(fset, path, repairSelectors(src), parser.SkipObjectResolution)
		if f != nil && f.Name != nil && f.Name.Name != "" && f.Name.Name != "_" {
			asts = append(asts, f)
		}
	}
	if len(asts) == 0 {
		return nil, fmt.Errorf("server: %s has no file with a package clause", pkgPath)
	}
	conf := types.Config{
		Importer:         imp,
		IgnoreFuncBodies: true,
		FakeImportC:      true,
		Error:            func(error) {},
	}
	if ei.goVersion != nil {
		conf.GoVersion = typecheck.LangVersion(ei.goVersion(dir))
	}
	pkg, _ := conf.Check(pkgPath, fset, asts, nil)
	// A canceled check left imports unresolved, which must not be remembered.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pkg, nil
}
