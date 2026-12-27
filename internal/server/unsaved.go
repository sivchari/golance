package server

import (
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
// read, unsaved or just written, for as long as it stays the same. What it
// holds is replaced and never changed, so mu is held only to read or store it.
type unsavedIndex struct {
	mu sync.Mutex
	// built is what the latest query took from each check.
	built map[weak.Pointer[check.CheckedPackage]]*unsavedUnit
	// open is how the latest query found each open file, by path.
	open map[string]openRecord
	// view is made of units, see viewOf.
	units map[uint64]*unsavedUnit
	view  *xref.Unsaved
}

// unsavedUnit is what one check built.
type unsavedUnit struct {
	saved    uint64            // the blob renames compare the check with
	compared bool              // renames were looked for
	renames  map[string]string // see index.MemberRenames
	renamed  map[string]string // what facts were written with
	facts    store.UnitBlob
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

// viewOf returns the view of units, the same one for as long as they are.
func (u *unsavedIndex) viewOf(units map[uint64]*unsavedUnit) *xref.Unsaved {
	u.mu.Lock()
	last, view := u.units, u.view
	u.mu.Unlock()
	if maps.Equal(last, units) {
		return view
	}
	view = nil
	if len(units) > 0 {
		facts, renamed := make(map[uint64]store.UnitBlob, len(units)), make(map[string]string)
		for hash, unit := range units {
			facts[hash] = unit.facts
			maps.Copy(renamed, unit.renamed)
		}
		view = xref.NewUnsaved(facts, renamed)
	}
	u.mu.Lock()
	u.units, u.view = units, view
	u.mu.Unlock()
	return view
}

// overUnsaved returns h answering index queries from the content held, where
// the index has not read it.
func overUnsaved(h sessionRequest) sessionRequest {
	return func(s *Server, ctx context.Context, params json.RawMessage) (any, error) {
		return h(s, s.withUnsaved(ctx), params)
	}
}

// withUnsaved returns ctx in which queries of the index read, in place of what
// it records of them, the packages whose content it has not read. Reading
// them waits for their checks.
func (s *Server) withUnsaved(ctx context.Context) context.Context {
	return xref.WithUnsaved(ctx, func() *xref.Unsaved {
		units := make(map[uint64]*unsavedUnit)
		for _, sess := range s.sessions() {
			sess.addUnsaved(ctx, units)
		}
		// A canceled query built only some of them.
		if ctx.Err() != nil {
			return nil
		}
		return s.unsavedIdx.viewOf(units)
	})
}

// noFacts stands for a package whose content cannot be turned into facts: what
// the index records of it would be answered at lines that content may not have.
var noFacts = sync.OnceValue(func() *unsavedUnit {
	// Building nothing cannot fail.
	facts, _ := store.NewBuilder().Build()
	return &unsavedUnit{facts: store.UnitBlob{Facts: facts}}
})

// unsavedCheck is a package a query replaces the record of. The zero value is
// one not started.
type unsavedCheck struct {
	hash uint64
	cp   *check.CheckedPackage // nil if u is noFacts
	u    *unsavedUnit
}

// addUnsaved adds to units, by package hash, the facts that stand in for what
// s's index records.
func (s *Server) addUnsaved(ctx context.Context, units map[uint64]*unsavedUnit) {
	ws, idx := s.workspace(), s.idx.Load()
	if ws == nil || idx == nil {
		return
	}
	files, own := s.unrecordedUnits(ctx, ws, idx)
	s.unsavedIdx.mu.Lock()
	last := s.unsavedIdx.built
	s.unsavedIdx.mu.Unlock()
	names := slices.Collect(maps.Keys(files))
	checks := make([]unsavedCheck, len(names))
	// Every package is checked before any facts are written: each refers to
	// the others' members by the names their renames give.
	fanOut(ctx, len(names), func(i int) {
		_, edited := own[names[i]]
		checks[i] = s.checkUnsaved(ctx, ws, idx, names[i], files[names[i]], edited, last)
	})
	renamed := make(map[string]string)
	for _, c := range checks {
		if c.u != nil {
			maps.Copy(renamed, c.u.renames)
		}
	}
	fanOut(ctx, len(checks), func(i int) { s.writeUnsaved(ctx, ws, &checks[i], renamed) })
	built := make(map[weak.Pointer[check.CheckedPackage]]*unsavedUnit, len(checks))
	for _, c := range checks {
		if c.u == nil {
			continue
		}
		units[c.hash] = c.u
		if c.cp != nil {
			built[weak.Make(c.cp)] = c.u
		}
	}
	s.unsavedIdx.mu.Lock()
	s.unsavedIdx.built = built
	s.unsavedIdx.mu.Unlock()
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
func (s *Server) checkUnsaved(ctx context.Context, ws *workspace, idx *indexState, unit, file string, edited bool, last map[weak.Pointer[check.CheckedPackage]]*unsavedUnit) unsavedCheck {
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
		return unsavedCheck{hash: store.Hash(unit), u: noFacts()}
	}
	// An unrecorded package has no blob, and nothing to rename.
	pointer, _ := idx.db.GetUnit(ctx, store.Hash(unit))
	u := last[weak.Make(cp)]
	if u == nil || u.saved != pointer.BlobKey || edited && !u.compared {
		u = &unsavedUnit{saved: pointer.BlobKey, compared: edited, renames: make(map[string]string)}
		// An external test package is checked under a path of its own, and
		// nothing imports it.
		if edited && pointer.BlobKey != 0 && cp.PkgPath() == unit {
			if err := memberRenames(ctx, idx, u, cp); err != nil {
				s.logUnsaved(ctx, unit, err)
			}
		}
	}
	return unsavedCheck{hash: store.Hash(check.ImportPath(cp.PkgPath())), cp: cp, u: u}
}

// writeUnsaved gives c the facts of its check written with renamed, unless it
// has them.
func (s *Server) writeUnsaved(ctx context.Context, ws *workspace, c *unsavedCheck, renamed map[string]string) {
	cp, u := c.cp, c.u
	if cp == nil || u.facts.Facts != nil && maps.Equal(u.renamed, renamed) {
		return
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
		c.cp, c.u = nil, noFacts()
		return
	}
	c.u = &unsavedUnit{saved: u.saved, compared: u.compared, renames: u.renames, renamed: renamed, facts: facts}
}

// logUnsaved logs why the content of pkgPath is not in the answer of a query
// still wanted.
func (s *Server) logUnsaved(ctx context.Context, pkgPath string, err error) {
	if ctx.Err() == nil {
		s.logger.Printf("server: index unsaved content of %s: %v", pkgPath, err)
	}
}

// memberRenames fills u.renames by comparing cp with the export data the index
// records of its package.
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
	return nil
}

// unrecordedUnits returns a file to check of each package whose facts in the
// index are not of the content held now, unsaved or written: one with an open
// file, or a file written on disk, that the index did not read as it is and,
// when what a package declares differs, each importer of it that is open or was
// recorded with type errors. An importer that is neither is taken to still mean
// what it did, although its types may satisfy an interface they did not before.
// Files written in more packages than markCheckLimit at once are left to the
// index. own holds those of files whose own content differs from the record;
// the others are only importers.
func (s *Server) unrecordedUnits(ctx context.Context, ws *workspace, idx *indexState) (files, own map[string]string) {
	files, open := s.unrecordedOpen(ctx, ws, idx)
	written := s.unrecordedWritten(ctx, ws, idx)
	maps.Copy(files, written)
	own = maps.Clone(files)

	var declaring []string // packages declaring other than what was recorded
	changed, _ := s.unsaved.changed()
	for _, path := range changed {
		if pkgPath, _, _, ok := ws.graphSrc.PackageForFile(path); ok {
			declaring = append(declaring, pkgPath)
		}
	}
	for pkgPath := range written {
		if s.pending.current().has(pkgPath) {
			declaring = append(declaring, pkgPath)
		}
	}
	for _, pkgPath := range declaring {
		for _, importer := range ws.snap.ClosureUnits(pkgPath) {
			if file, ok := open[importer]; ok {
				files[importer] = file
				continue
			}
			report, err := idx.db.Report(store.Hash(importer))
			if pkg, ok := ws.snap.Package(importer); ok && err == nil && report != nil && len(pkg.GoFiles) > 0 {
				files[importer] = pkg.GoFiles[0]
			}
		}
	}
	return files, own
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
	upTo, written := s.written.latest(), s.written.current()
	if written == nil {
		return nil
	}
	relative := RelativeIndexPaths(ws.root)
	files := make(map[string]string)
	var recorded []string
	for pkgPath := range written.paths {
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
		recorded, files = slices.Collect(maps.Keys(written.paths)), nil
	}
	s.written.done(upTo, recorded)
	return files
}
