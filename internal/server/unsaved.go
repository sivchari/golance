package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
	"github.com/sivchari/golance/internal/xref"
	"go.lsp.dev/uri"
)

// unsavedIndex holds what queries built from the content the index has not
// read, unsaved or just written, for as long as it stays the same. A unit or
// open map stored is never changed, so mu is held only to read or store one.
type unsavedIndex struct {
	mu sync.Mutex
	// built is what was last taken from each check still held.
	built map[weak.Pointer[check.CheckedPackage]]*unsavedUnit
	// open is how the latest query found each open file, by path.
	open map[string]openRecord
}

// unsavedUnit is what one check built.
type unsavedUnit struct {
	saved    uint64            // the blob renames compare the check with
	compared bool              // renames were looked for
	renames  map[string]string // see index.MemberRenames
	diff     *index.DeclDiff   // what differs from saved, nil if not looked for
	renamed  map[string]string // what facts were written with
	facts    *xref.UnsavedUnit // nil until a query reads them
}

// openRecord is what was last found of an open file's content, which holds
// while the content and the graph do.
type openRecord struct {
	content  [sha256.Size]byte
	graph    *graph.Snapshot
	unit     string // "" for a file of no package of the workspace
	record   uint64 // the content hash of the record compared with content
	recorded bool   // the record was built from content
}

// overUnsaved returns h answering index queries from the content held, where
// the index has not read it.
func overUnsaved(h sessionRequest) sessionRequest {
	return func(s *Server, ctx context.Context, params json.RawMessage) (any, error) {
		return h(s, s.withUnsaved(ctx), params)
	}
}

// withUnsaved returns ctx in which queries of the index read, in place of what
// it records of them, the packages whose content it has not read. Reading one
// waits for its check, and not for those of packages the query does not read.
func (s *Server) withUnsaved(ctx context.Context) context.Context {
	return xref.WithUnsaved(ctx, func() *xref.Unsaved {
		units, renamed := make(map[uint64]func() *unsavedUnit), make(map[string]string)
		for _, sess := range s.sessions() {
			sess.addUnsaved(ctx, units, renamed)
		}
		// A canceled query checked only some of the edited packages.
		if ctx.Err() != nil || len(units) == 0 {
			return nil
		}
		return xref.NewUnsaved(slices.Collect(maps.Keys(units)), func(hashes []uint64) []*xref.UnsavedUnit {
			facts := make([]*xref.UnsavedUnit, len(hashes))
			fanOut(ctx, len(hashes), func(i int) { facts[i] = units[hashes[i]]().facts })
			for i := range facts {
				// Not started, for a query no longer wanted.
				if facts[i] == nil {
					facts[i] = noFacts().facts
				}
			}
			return facts
		}, renamed)
	})
}

// noFacts stands for a package whose content cannot be turned into facts: what
// the index records of it would be answered at lines that content may not have.
var noFacts = sync.OnceValue(func() *unsavedUnit {
	// Building nothing cannot fail.
	facts, _ := store.NewBuilder().Build()
	return &unsavedUnit{facts: xref.NewUnsavedUnit(&store.UnitBlob{Facts: facts})}
})

// unsavedCheck is a package a query replaces the record of. The zero value is
// one not started.
type unsavedCheck struct {
	cp *check.CheckedPackage // nil if u is noFacts
	u  *unsavedUnit
}

// addUnsaved adds to units, by package hash, what builds the facts that stand
// in for what s's index records, and to renamed the SymbolIDs they write in
// place of others. Only the edited packages are checked at once: the facts of
// every package refer to their members by the names their renames give.
func (s *Server) addUnsaved(ctx context.Context, units map[uint64]func() *unsavedUnit, renamed map[string]string) {
	ws, idx := s.workspace(), s.idx.Load()
	if ws == nil || idx == nil {
		return
	}
	files, open, declaring := s.unrecordedUnits(ctx, ws, idx)
	s.unsavedIdx.mu.Lock()
	// Nothing is kept once the index has read everything.
	maps.DeleteFunc(s.unsavedIdx.built, func(cp weak.Pointer[check.CheckedPackage], _ *unsavedUnit) bool {
		return len(files) == 0 || cp.Value() == nil
	})
	s.unsavedIdx.mu.Unlock()

	edited := slices.Collect(maps.Keys(files))
	checks := make([]unsavedCheck, len(edited))
	fanOut(ctx, len(edited), func(i int) { checks[i] = s.checkUnsaved(ctx, ws, idx, edited[i], files[edited[i]], true) })
	mine := make(map[string]string)
	for _, c := range checks {
		if c.u != nil {
			maps.Copy(mine, c.u.renames)
		}
	}
	maps.Copy(renamed, mine)

	for i, unit := range edited {
		units[store.Hash(unit)] = sync.OnceValue(func() *unsavedUnit { return s.writeUnsaved(ctx, ws, checks[i], mine) })
	}
	reading := s.status.stale() != nil
	var records *index.Records
	if !reading {
		records = standingRecords(ws, idx, declaring, edited, checks)
	}
	for unit, pkg := range unrecordedImporters(ctx, ws, idx, declaring, files, open, records, reading) {
		units[store.Hash(unit)] = sync.OnceValue(func() *unsavedUnit {
			if file, ok := open[unit]; ok {
				return s.writeUnsaved(ctx, ws, s.checkUnsaved(ctx, ws, idx, unit, file, false), mine)
			}
			cp, err := ws.engine.CheckDetached(ctx, pkg.Dir, ws.snap.IsExternalTestOfRoot(pkg))
			if err != nil {
				s.logUnsaved(ctx, unit, err)
				return noFacts()
			}
			if check.ImportPath(cp.PkgPath()) != unit {
				return noFacts()
			}
			return s.writeUnsaved(ctx, ws, unsavedCheck{cp: cp, u: &unsavedUnit{}}, mine)
		})
	}
}

// unrecordedImporters selects unedited packages whose index records may no
// longer describe the declarations they use.
func unrecordedImporters(ctx context.Context, ws *workspace, idx *indexState, declaring []string, files, open map[string]string, records *index.Records, reading bool) map[string]*graph.Package {
	importers := make(map[string]*graph.Package)
	for _, path := range declaring {
		for _, unit := range ws.snap.ClosureUnits(path) {
			if ctx.Err() != nil {
				return nil
			}
			pkg, ok := ws.snap.Package(unit)
			if !ok || !pkg.Root && !ws.snap.IsExternalTestOfRoot(pkg) {
				continue
			}
			if _, edited := files[unit]; edited || records != nil && records.Stand(ctx, unit) {
				continue
			}
			// While a save is being indexed, queries wait for the new records
			// unless a type error already made one incomplete.
			if _, isOpen := open[unit]; reading && !isOpen {
				if report, err := idx.db.Report(store.Hash(unit)); err != nil || report == nil {
					continue
				}
			}
			importers[unit] = pkg
		}
	}
	return importers
}

// standingRecords returns what tells which importers of the packages declaring
// their records still answer for, nil if any declaration could not be compared.
func standingRecords(ws *workspace, idx *indexState, declaring, edited []string, checks []unsavedCheck) *index.Records {
	var diffs []*index.DeclDiff
	for _, pkgPath := range declaring {
		i := slices.Index(edited, check.ImportPath(pkgPath))
		if i < 0 || checks[i].u == nil || checks[i].u.diff == nil {
			return nil
		}
		diffs = append(diffs, checks[i].u.diff)
	}
	return index.NewRecords(ws.snap, idx.db, idx.cas, diffs)
}

// fanOut runs do for each index below n, as many at once as
// xrefConcurrencyLimit allows, and starts no more once ctx ends. A panic in do
// is raised again in the caller, whose request recovers it.
func fanOut(ctx context.Context, n int, do func(i int)) {
	var (
		wg       sync.WaitGroup
		panicked atomic.Pointer[string]
	)
	slots := make(chan struct{}, xrefConcurrencyLimit())
	for i := range n {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					msg := fmt.Sprintf("%v\n%s", r, debug.Stack())
					panicked.Store(&msg)
				}
				<-slots
			}()
			do(i)
		})
	}
	wg.Wait()
	if msg := panicked.Load(); msg != nil {
		panic(*msg)
	}
}

// checkUnsaved returns the check of unit, asked for by file, with what last
// built from it. Its member names are compared with the record only if edited:
// an importer declares what was recorded.
func (s *Server) checkUnsaved(ctx context.Context, ws *workspace, idx *indexState, unit, file string, edited bool) unsavedCheck {
	cp, err := ws.engine.Get(ctx, file)
	// A check begun before the index opened lacks what it could not yet
	// import, and so would the facts.
	for range joinedChecks {
		if err != nil || !cp.Partial() {
			break
		}
		cp, err = ws.engine.Get(ctx, file)
	}
	if err != nil {
		s.logUnsaved(ctx, unit, err)
		return unsavedCheck{u: noFacts()}
	}
	// A file written since the graph was loaded may name another package.
	if check.ImportPath(cp.PkgPath()) != unit {
		return unsavedCheck{u: noFacts()}
	}
	// An unrecorded package has no blob, and nothing to rename.
	pointer, _ := idx.db.GetUnit(ctx, store.Hash(unit))
	u := s.keptUnsaved(cp)
	if u == nil || u.saved != pointer.BlobKey || edited && !u.compared {
		u = &unsavedUnit{saved: pointer.BlobKey, compared: edited, renames: make(map[string]string)}
		// An external test package is checked under a path of its own, and
		// nothing imports it.
		if edited && pointer.BlobKey != 0 && cp.PkgPath() == unit {
			if err := memberRenames(ctx, idx, u, cp); err != nil {
				s.logUnsaved(ctx, unit, err)
			}
		}
		s.keepUnsaved(cp, u)
	}
	return unsavedCheck{cp: cp, u: u}
}

// keptUnsaved returns what cp built, if it is still held.
func (s *Server) keptUnsaved(cp *check.CheckedPackage) *unsavedUnit {
	s.unsavedIdx.mu.Lock()
	defer s.unsavedIdx.mu.Unlock()
	return s.unsavedIdx.built[weak.Make(cp)]
}

// keepUnsaved records u as what cp built.
func (s *Server) keepUnsaved(cp *check.CheckedPackage, u *unsavedUnit) {
	s.unsavedIdx.mu.Lock()
	defer s.unsavedIdx.mu.Unlock()
	if s.unsavedIdx.built == nil {
		s.unsavedIdx.built = make(map[weak.Pointer[check.CheckedPackage]]*unsavedUnit)
	}
	s.unsavedIdx.built[weak.Make(cp)] = u
}

// writeUnsaved returns c's unit with the facts of its check written with
// renamed, writing them unless it has them.
func (s *Server) writeUnsaved(ctx context.Context, ws *workspace, c unsavedCheck, renamed map[string]string) *unsavedUnit {
	cp, u := c.cp, c.u
	if cp == nil {
		return cmp.Or(u, noFacts())
	}
	if u.facts != nil && maps.Equal(u.renamed, renamed) {
		return u
	}
	imports := ws.imports(ctx)
	enc := &typecheck.PathEncoder{Declaring: ws.graphSrc.DeclaringPath, Renamed: renamed, Import: func(path string) (*types.Package, error) {
		if path == cp.PkgPath() {
			return cp.Package(), nil
		}
		return imports.Import(path)
	}}
	facts, err := index.Unsaved(cp.FileSet(), cp.Package(), cp.Info(), cp.Files(), enc)
	if err != nil {
		s.logUnsaved(ctx, cp.PkgPath(), err)
		return noFacts()
	}
	u = &unsavedUnit{saved: u.saved, compared: u.compared, renames: u.renames, diff: u.diff, renamed: renamed, facts: xref.NewUnsavedUnit(&facts)}
	s.keepUnsaved(cp, u)
	return u
}

// logUnsaved logs why the content of pkgPath is not in the answer of a query
// still wanted.
func (s *Server) logUnsaved(ctx context.Context, pkgPath string, err error) {
	if ctx.Err() == nil {
		s.logger.Printf("server: index unsaved content of %s: %v", pkgPath, err)
	}
}

// memberRenames fills u.renames and u.diff by comparing cp with the export data
// the index records of its package.
func memberRenames(ctx context.Context, idx *indexState, u *unsavedUnit, cp *check.CheckedPackage) error {
	blob, ok, err := idx.cas.Get(ctx, u.saved)
	if err != nil || !ok {
		return err
	}
	unit, err := store.DecodeUnitBlob(blob)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	saved, err := typecheck.ReadExport(unit.Export, fset, cp.PkgPath(), typecheck.NewCache())
	if err != nil {
		return err
	}
	index.MemberRenames(u.renames, fset, saved, cp.FileSet(), cp.Package())
	u.diff = index.CompareDeclarations(fset, saved, cp.FileSet(), cp.Package())
	return nil
}

// unrecordedUnits returns one file per changed package, one per open package,
// and the packages whose declarations may affect their importers.
func (s *Server) unrecordedUnits(ctx context.Context, ws *workspace, idx *indexState) (files, open map[string]string, declaring []string) {
	files, open = s.unrecordedOpen(ctx, ws, idx)
	written := s.unrecordedWritten(ctx, ws, idx)
	maps.Copy(files, written)

	changed, _ := s.unsaved.changed()
	for _, path := range changed {
		if pkgPath, _, _, ok := ws.graphSrc.PackageForFile(path); ok {
			declaring = append(declaring, pkgPath)
		}
	}
	for pkgPath := range written {
		if s.status.stale().has(pkgPath) {
			declaring = append(declaring, pkgPath)
		}
	}
	return files, open, declaring
}

// unrecordedOpen returns, by package, an open file of each package of the
// workspace that has one, and of those among them the index did not read one of
// as it is held. A file is parsed or read from disk only when its content, the
// graph or the record of its package is not what it was.
func (s *Server) unrecordedOpen(ctx context.Context, ws *workspace, idx *indexState) (unrecorded, open map[string]string) {
	unrecorded, open = make(map[string]string), make(map[string]string)
	relative := RelativeIndexPaths(ws.root)
	s.unsavedIdx.mu.Lock()
	last := s.unsavedIdx.open
	s.unsavedIdx.mu.Unlock()
	snap := ws.graphSrc.Snapshot()
	compared := make(map[string]openRecord)
	for _, path := range s.overlay.OpenFiles() {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		_, _, hash, _ := s.overlay.Get(uri.File(path))
		r := last[path]
		if r.content != hash || r.graph != snap {
			r = openRecord{content: hash, graph: snap}
			// Finding the package parses the file's build constraints.
			if pkgPath, _, _, ok := ws.graphSrc.PackageForFile(path); ok {
				unit := check.ImportPath(pkgPath)
				if ws.graphSrc.IsRoot(pkgPath) || ws.graphSrc.IsRoot(strings.TrimSuffix(unit, "_test")) {
					r.unit = unit
				}
			}
		}
		if r.unit != "" {
			open[r.unit] = path
			pointer, err := idx.db.GetUnit(ctx, store.Hash(r.unit))
			if err != nil {
				unrecorded[r.unit] = path
				continue
			}
			if r.record != pointer.ContentHash {
				r.record = pointer.ContentHash
				r.recorded = !differsFromDisk(path, hash) && index.Recorded(ws.snap, r.unit, &pointer, path, relative)
			}
			if !r.recorded {
				unrecorded[r.unit] = path
			}
		}
		compared[path] = r
	}
	s.unsavedIdx.mu.Lock()
	s.unsavedIdx.open = compared
	s.unsavedIdx.mu.Unlock()
	return unrecorded, open
}

// unrecordedWritten returns, by unit, a file of each unit written on disk that
// the index has not read, and forgets those packages whose units it has. More
// than markCheckLimit of them are forgotten too: the index rebuilds so many.
func (s *Server) unrecordedWritten(ctx context.Context, ws *workspace, idx *indexState) map[string]string {
	upTo, written := s.status.latest(), s.status.paths()
	if len(written) == 0 {
		return nil
	}
	relative := RelativeIndexPaths(ws.root)
	files := make(map[string]string)
	var recorded []string
	for _, pkgPath := range written {
		read := true
		for _, unit := range []string{pkgPath, pkgPath + "_test"} {
			pkg, ok := ws.snap.Package(unit)
			if !ok || len(pkg.GoFiles) == 0 {
				continue
			}
			pointer, err := idx.db.GetUnit(ctx, store.Hash(unit))
			if err != nil || !index.Recorded(ws.snap, unit, &pointer, "", relative) {
				files[unit] = pkg.GoFiles[0]
				read = false
			}
		}
		if read {
			recorded = append(recorded, pkgPath)
		}
	}
	if len(files) > markCheckLimit {
		recorded, files = written, nil
	}
	s.status.recorded(upTo, recorded)
	return files
}
