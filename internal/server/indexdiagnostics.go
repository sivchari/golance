package server

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
)

// indexDiagnostics is the state of the diagnostics published from the facts
// index, for the files no open package speaks for.
type indexDiagnostics struct {
	// mu is held from deciding what to publish for a file until it is sent, so
	// that the engine's results and the index's cannot overtake each other. It
	// is taken before Server.diagMu.
	mu sync.Mutex
	// checked maps each file that an open package's check speaks for to its
	// directory.
	checked map[string]string
	// published holds what the client was last sent from the index for a file.
	// A nil entry marks a file the client may show something else for.
	published map[string][]check.Diag
	// unsaved holds, by package, the reports made from unsaved content of the
	// packages nothing is open in, which stand in for the index's.
	unsaved map[string]index.Report
	// updating counts, by package, the reindexes under way that affect it, and
	// pending those of them that have yet to check it. ended counts the
	// reindexes over. See reindexProgress.
	updating, pending map[string]int
	ended             int
	// onChecked, set by tests, is called once a reindex has checked a package.
	onChecked func(pkgPath string)
	// verified reports that the open index has been compared with the files on
	// disk, before which what it records may describe content long gone.
	verified atomic.Bool
}

// hasOpenGoFile reports whether a Go file in dir is open. An open go.mod or
// template beside them does not make their package an open one.
func (s *Server) hasOpenGoFile(dir string) bool {
	return slices.ContainsFunc(s.overlay.OpenFilesInDir(dir), func(path string) bool {
		return s.kindOf(path) == kindGo
	})
}

// claimCheckedLocked records that the check of an open package in dir speaks
// for files, and returns those of them to publish as clean: the ones shown
// errors from the index that the check did not find. s.indexDiags.mu must be
// held.
func (s *Server) claimCheckedLocked(dir string, files []string, byFile map[string]bool) []string {
	d := &s.indexDiags
	if !s.hasOpenGoFile(dir) {
		return nil
	}
	if d.checked == nil {
		d.checked = make(map[string]string)
	}
	var clean []string
	for _, f := range files {
		d.checked[f] = dir
		if _, ok := d.published[f]; !ok {
			continue
		}
		delete(d.published, f)
		if !byFile[f] {
			clean = append(clean, f)
		}
	}
	return clean
}

// markPublishedElsewhereLocked records that files now show something other than
// what the index published for them. s.indexDiags.mu must be held.
func (s *Server) markPublishedElsewhereLocked(files []string) {
	for _, f := range files {
		if _, ok := s.indexDiags.published[f]; ok {
			s.indexDiags.published[f] = nil
		}
	}
}

// releaseDiagnostics hands the diagnostics of released, files of one
// directory that no open package speaks for any more, back to the index, along
// with those of the rest of the directory if no file of it stays open. With no
// index to take them, the files are cleared.
func (s *Server) releaseDiagnostics(released []string) {
	d := &s.indexDiags
	d.mu.Lock()
	dir := filepath.Dir(released[0])
	if !s.hasOpenGoFile(dir) {
		for f, checkedDir := range d.checked {
			if checkedDir == dir && !slices.Contains(released, f) {
				released = append(released, f)
			}
		}
	}
	for _, f := range released {
		delete(d.checked, f)
	}
	if s.idx.Load() == nil || !d.verified.Load() {
		d.mu.Unlock()
		for _, f := range released {
			s.clearDiagnosticsForClosedFile(f)
		}
		return
	}

	if d.published == nil {
		d.published = make(map[string][]check.Diag)
	}
	for _, f := range released {
		if s.forgetPublished(f) {
			d.published[f] = nil
		} else {
			delete(d.published, f)
		}
	}
	d.mu.Unlock()

	s.spawnIndexDiagnostics()
}

// forgetPublished drops path from what the open packages' checks published,
// reporting whether they had published diagnostics for it.
func (s *Server) forgetPublished(path string) bool {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	found := false
	for pkgPath, files := range s.diagFiles {
		if !files[path] {
			continue
		}
		found = true
		delete(files, path)
		delete(s.syntaxOnly, path)
		if len(files) == 0 {
			delete(s.diagFiles, pkgPath)
		}
	}
	return found
}

// spawnIndexDiagnostics runs publishIndexDiagnostics on its own goroutine,
// keeping the index open while it reads.
func (s *Server) spawnIndexDiagnostics() {
	ws := s.workspace()
	if ws == nil {
		return
	}
	s.spawn(func(context.Context) {
		idx := s.idx.Load()
		if idx == nil || !s.beginReindex(idx) {
			return
		}
		defer s.reindexWG.Done()
		s.publishIndexDiagnostics()
	})
}

// publishIndexDiagnostics brings what the client shows for the files no open
// package speaks for in line with what the index records, sending only the
// files that changed. A package a reindex has yet to check stays as it is
// shown. The caller keeps the index from being closed meanwhile.
func (s *Server) publishIndexDiagnostics() {
	d := &s.indexDiags
	if !d.verified.Load() {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	// Read under mu, so that an older reading cannot be published after a
	// newer one.
	idx, ws := s.idx.Load(), s.workspace()
	if idx == nil || ws == nil {
		return
	}
	reports, err := index.Reports(idx.db, ws.root, RelativeIndexPaths(ws.root))
	if err != nil {
		if !reindexDBClosedUnderfoot(err) {
			s.logger.Printf("server: read workspace diagnostics: %v", err)
		}
		return
	}
	want := closedFileDiagnostics(ws.snap, withUnsaved(reports, d.unsaved), s.overlay.ReadFile)
	s.addClauseFindings(ws, want)
	s.publishFromIndexLocked(want, d.pendingFilesLocked(ws.snap))
}

// publishFromIndexLocked sends what differs between want and what was last
// sent, leaving the files of held alone. s.indexDiags.mu must be held.
func (s *Server) publishFromIndexLocked(want map[string][]check.Diag, held map[string]bool) {
	d := &s.indexDiags
	if d.published == nil {
		d.published = make(map[string][]check.Diag)
	}
	for file, diags := range want {
		if s.spokenFor(file) {
			delete(d.published, file)
			continue
		}
		if old, ok := d.published[file]; held[file] || ok && reflect.DeepEqual(old, diags) {
			continue
		}
		d.published[file] = diags
		s.notifyDiagnostics(file, groupDiagsByFile(diags)[file])
	}
	for file := range d.published {
		if _, ok := want[file]; ok || held[file] {
			continue
		}
		delete(d.published, file)
		if !s.spokenFor(file) {
			s.notifyDiagnostics(file, nil)
		}
	}
}

// spokenFor reports whether something other than the index publishes file's
// diagnostics. s.indexDiags.mu must be held.
func (s *Server) spokenFor(file string) bool {
	if _, ok := s.indexDiags.checked[file]; ok {
		return true
	}
	if _, _, _, open := s.overlay.Get(uri.File(file)); open {
		return true
	}
	return s.ownedElsewhere(file)
}

// clearIndexDiagnostics withdraws every diagnostic published from the index.
func (s *Server) clearIndexDiagnostics() {
	d := &s.indexDiags
	d.mu.Lock()
	defer d.mu.Unlock()
	d.verified.Store(false)
	for file := range d.published {
		s.notifyDiagnostics(file, nil)
	}
	d.published, d.checked, d.unsaved = nil, nil, nil
}

// closedFileDiagnostics returns, by file, what of reports holds for the files
// as snap has them. Type errors are left out wherever golance cannot vouch for
// what they were checked against: nothing is better than a false error in a
// file nobody is looking at. read tells what the files of an import hold now.
func closedFileDiagnostics(snap *graph.Snapshot, reports []index.Report, read func(string) ([]byte, error)) map[string][]check.Diag {
	unresolved := make(map[string]bool)
	for i := range reports {
		if reports[i].Unresolved {
			unresolved[reports[i].PkgPath] = true
		}
	}
	doubt := doubtfulImports{snap: snap, unresolved: unresolved, seen: make(map[string]bool), read: read, unprovided: make(map[string]bool)}

	out := make(map[string][]check.Diag)
	for i := range reports {
		r := &reports[i]
		pkg, ok := snap.Packages[r.PkgPath]
		if !ok || !inWorkspace(snap, pkg) {
			continue
		}
		trusted, testsTrusted := doubt.trust(r, pkg)
		current := currentFiles{pkg: pkg, seen: make(map[string]bool)}
		for _, diag := range r.Diagnostics {
			vouched := trusted && (testsTrusted || !strings.HasSuffix(diag.File, "_test.go"))
			// An import rule holds whatever did not resolve.
			if diag.Source != check.SourceSyntax && !diag.Rule && !vouched && !doubt.noProvider(&diag) {
				continue
			}
			if current.has(diag.File) {
				out[diag.File] = append(out[diag.File], diag)
			}
		}
	}
	return out
}

// inWorkspace reports whether pkg is checked as part of the workspace: a
// workspace package or the external test package of one.
func inWorkspace(snap *graph.Snapshot, pkg *graph.Package) bool {
	return pkg.Root || snap.IsExternalTestOfRoot(pkg)
}

// checkedAfter reports whether the index checks imp no earlier than pkg, which
// imports it.
func checkedAfter(snap *graph.Snapshot, pkg *graph.Package, imp string) bool {
	d, ok := snap.Packages[imp]
	return ok && d.Root && imp != pkg.ImportPath && (len(d.GoFiles) > 0 || len(d.TestGoFiles) > 0) && !snap.Before(imp, pkg.ImportPath)
}

// doubtfulImports finds the workspace packages that depend on an import that
// did not resolve.
type doubtfulImports struct {
	snap       *graph.Snapshot
	unresolved map[string]bool
	seen       map[string]bool // package path -> whether it or a dependency is unresolved
	read       func(string) ([]byte, error)
	unprovided map[string]bool // import path -> whether no file of it has a package clause
}

// noProvider reports whether diag says that an import of a workspace package
// failed for want of a package clause, and the files bear that out: then it
// holds whatever else did not resolve.
func (d *doubtfulImports) noProvider(diag *check.Diag) bool {
	path, ok := check.NoProviderImport(diag.Message)
	if !ok {
		return false
	}
	if none, ok := d.unprovided[path]; ok {
		return none
	}
	pkg, ok := d.snap.Packages[path]
	none := ok && pkg.Root && len(pkg.GoFiles) > 0 && !slices.ContainsFunc(pkg.GoFiles, func(file string) bool {
		src, err := d.read(file)
		if err != nil {
			// Unread, it may well have one.
			return true
		}
		_, err = parser.ParseFile(token.NewFileSet(), file, src, parser.PackageClauseOnly)
		return err == nil
	})
	d.unprovided[path] = none
	return none
}

// trust reports whether the type errors r holds for pkg can be published, and
// whether those in its test files can.
func (d *doubtfulImports) trust(r *index.Report, pkg *graph.Package) (all, tests bool) {
	all = !r.Cgo && !d.unresolved[r.PkgPath] && !d.any(r.PkgPath, pkg.Imports) && !d.any(r.PkgPath, pkg.TestImports)
	// A package checked before one its test files import was checked against
	// whatever that one was at the time.
	tests = r.Fresh || !slices.ContainsFunc(pkg.TestImports, func(imp string) bool { return checkedAfter(d.snap, pkg, imp) })
	return all, tests
}

// any reports whether one of imports of path leads to an unresolved import.
func (d *doubtfulImports) any(path string, imports []string) bool {
	return slices.ContainsFunc(imports, func(imp string) bool { return imp != path && d.has(imp) })
}

func (d *doubtfulImports) has(path string) bool {
	if len(d.unresolved) == 0 {
		return false
	}
	if doubtful, ok := d.seen[path]; ok {
		return doubtful
	}
	d.seen[path] = false // ends a cycle, which only a broken graph has
	pkg, ok := d.snap.Packages[path]
	if !ok || !pkg.Root {
		return false
	}
	doubtful := d.unresolved[path] || d.any(path, pkg.Imports)
	d.seen[path] = doubtful
	return doubtful
}

// currentFiles tells which files are still part of pkg: a file may have been
// deleted, or excluded by a build constraint, since the index last saw it.
type currentFiles struct {
	pkg  *graph.Package
	seen map[string]bool
}

func (c *currentFiles) has(file string) bool {
	current, ok := c.seen[file]
	if !ok {
		_, err := os.Stat(file)
		current = err == nil && !c.pkg.Excluded(file, os.ReadFile, false)
		c.seen[file] = current
	}
	return current
}
