package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	bolterrors "go.etcd.io/bbolt/errors"
	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
)

// handleDidOpen tracks the document's overlay content and, for Go source,
// focuses its package in the check engine (exempting it from LRU eviction), and
// schedules a recheck so diagnostics are published for a freshly opened
// file even before any edit. A file inside a graph-known NON-workspace
// package (GOROOT/module-cache — see workspace.nonWorkspacePackageForFile)
// skips ws.engine entirely: navigation for it is served by ws.depProvider
// instead (see resolveCheckedPackage), so focusing and scheduling an
// Engine recheck for it would only run its superseded export-data pipeline
// for no consumer — dependency source is immutable and assumed to compile
// (depcheck's own best-effort check.Config.Error), so it has no
// diagnostics worth publishing either.
//
// A didOpen arriving while s.workspace() is still nil — the async window
// between handleInitialize returning and its background graph load
// finishing (see lifecycle.go) — is queued via markPendingOpen instead of
// dropped: setWorkspace's own drainPendingOpens applies the same
// SetFocus/Invalidate to it once a workspace becomes available, mirroring
// handleDidSave's identical markDirty/drainDirty queue for a save landing
// while s.idx is nil — including its own re-check-after-mark race guard
// (see below): setWorkspace's Store/close/drainPendingOpens sequence can
// complete entirely in the window between this handler's own workspace()
// read and its markPendingOpen call, in which case that drain already ran
// over an empty pending set and would otherwise never see this path again.
func (s *Server) handleDidOpen(_ context.Context, params json.RawMessage) error {
	var p protocol.DidOpenTextDocumentParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	s.overlay.DidOpen(&p)
	path := p.TextDocument.URI.FsPath()
	s.symbolsChanged(path)
	s.scheduleModuleDiagnostics()
	if s.kindOf(path) != kindGo {
		// Syntax errors show at once, without a workspace.
		s.republishDiagnostics(path)
		return nil
	}
	ws := s.workspace()
	if ws == nil {
		s.markPendingOpen(path)
		// Re-read s.workspace(): if setWorkspace's install-and-drain raced
		// this call and already finished, ws is non-nil here, and draining
		// ourselves (a no-op if the race did not actually happen — this
		// path is simply not in the pending set anymore) closes the gap
		// rather than leaving path queued with nothing left to drain it.
		if ws = s.workspace(); ws != nil {
			s.drainPendingOpens(ws)
		}
		return nil
	}
	if _, ok := ws.nonWorkspacePackageForFile(path); ok {
		return nil
	}
	ws.engine.SetFocus(path)
	s.recheckChanged(ws, path)
	// Requests about the document wait for this handler to return, and none
	// of them needs the comparison: it takes tens of milliseconds where the
	// package has many dependencies.
	s.spawn(func(ctx context.Context) { s.selfHealFactsIfStale(ctx, ws, path) })
	return nil
}

// selfHealFactsIfStale checks path's package against the facts index and
// schedules a background reindex if it disagrees with what is now on disk
// — closing the gap left by reindexing only ever being triggered by
// handleDidSave: a package changed outside the editor (git checkout, pull,
// branch switch) otherwise never gets its facts refreshed until one of its
// files happens to be saved through the editor, which may never happen for
// a file the user only ever reads. idx==nil is a no-op: the very first
// successful build writes every package's facts from scratch, so there is
// nothing to repair yet, and s.reindex would have no *indexState to write
// through regardless.
//
// The comparison (index.PackageChanged) reads no source it does not have to,
// but still walks path's import closure.
func (s *Server) selfHealFactsIfStale(ctx context.Context, ws *workspace, path string) {
	idx := s.idx.Load()
	if idx == nil {
		return
	}
	pkgPath, ok := s.pkgPathForFile(path)
	if !ok {
		return
	}
	// Keeps the database open while it is compared with.
	if !s.beginReindex(idx) {
		return
	}
	defer s.reindexWG.Done()
	changed, err := index.PackageChanged(ctx, ws.snap, idx.db, pkgPath, index.DefaultToolchainFingerprint(), "", RelativeIndexPaths(ws.root))
	if err != nil {
		s.logger.Printf("golance: check facts for %s: %v", pkgPath, err)
		return
	}
	if !changed {
		return
	}
	s.markOutdated(ctx, pkgPath, path)
	s.spawn(func(ctx context.Context) { _ = s.reindexIfStillCurrent(ctx, ws, idx, pkgPath) })
}

// handleDidChange applies the content change to the document's overlay and
// rechecks its package at once, superseding a recheck still running for it,
// and its importers if what it declares changed (see recheckChanged). See
// handleDidOpen's doc for why a graph-known non-workspace file skips
// ws.engine.
func (s *Server) handleDidChange(_ context.Context, params json.RawMessage) error {
	var p protocol.DidChangeTextDocumentParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	if err := s.overlay.DidChange(&p); err != nil {
		return err
	}
	path := p.TextDocument.URI.FsPath()
	s.symbolsChanged(path)
	s.scheduleModuleDiagnostics()
	if s.kindOf(path) != kindGo {
		s.republishDiagnostics(path)
		return nil
	}
	ws := s.workspace()
	if ws == nil {
		return nil
	}
	if _, ok := ws.nonWorkspacePackageForFile(path); ok {
		return nil
	}
	s.analyzers.edited(filepath.Dir(path))
	s.recheckChanged(ws, path)
	return nil
}

// recheckChanged rechecks the package of path, whose content in the editor
// changed, and, if what path declares to its importers changed with it, the
// open packages that import it, directly or not.
func (s *Server) recheckChanged(ws *workspace, path string) {
	// Recorded first, so that every check scheduled below sees it.
	s.editorChanged(path)
	ws = cmp.Or(s.workspace(), ws)
	declarations := s.unsaved.update(path)
	// The edited package goes first: the engine holds dependency rechecks
	// back only while an edited one is outstanding.
	ws.engine.Invalidate(filepath.Dir(path))
	if declarations {
		s.recheckImporters(ws, path)
	}
	// An edit also puts off a recheck under way.
	if declarations || !s.closedRecheck.idle() {
		s.scheduleClosedRecheck()
	}
	s.republishPackageClauses(ws, path)
}

// recheckImporters drops the engine's checks of every package importing
// path's package, directly or not, and schedules a recheck of those with
// open files.
func (s *Server) recheckImporters(ws *workspace, path string) {
	pkgPath, _, _, ok := ws.graphSrc.PackageForFile(path)
	// A test file declares nothing to importers. The path is not looked for
	// among the package's files: one closed without ever being saved has left
	// them.
	if !ok || !ws.graphSrc.IsRoot(pkgPath) || strings.HasSuffix(path, "_test.go") {
		return
	}
	var open, closed []string
	for _, importer := range ws.snap.ClosureUnits(pkgPath) {
		pkg, ok := ws.snap.Package(importer)
		// The edited directory's units are the caller's to recheck.
		if !ok || pkg.Dir == filepath.Dir(path) {
			continue
		}
		if len(s.overlay.OpenFilesInDir(pkg.Dir)) > 0 {
			open = append(open, pkg.Dir)
		} else {
			closed = append(closed, pkg.Dir)
		}
	}
	ws.engine.Forget(closed)
	s.analyzers.dependenciesChanged(open)
	ws.engine.InvalidateDependency(open)
}

// handleDidSave refreshes the document's overlay with the saved text (if
// the client included it), schedules a recheck, and reindexes the saved
// package in the background — immediately if the facts index is ready, or
// once it becomes ready otherwise (see markDirty/drainDirty), rather than
// simply dropping the save: the facts index is nil not just before the
// very first successful build, but also briefly whenever revalidateIndex
// swaps out a stale one for a rebuilt one.
func (s *Server) handleDidSave(ctx context.Context, params json.RawMessage) error {
	var p protocol.DidSaveTextDocumentParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	if err := s.overlay.DidSave(&p); err != nil {
		return err
	}
	s.imports.stale()
	path := p.TextDocument.URI.FsPath()
	s.symbolsChanged(path)
	if s.kindOf(path) != kindGo {
		s.scheduleModuleDiagnostics()
		s.republishDiagnostics(path)
		return nil
	}
	s.modules.mu.Lock()
	s.modules.saves++
	s.modules.mu.Unlock()
	s.scheduleModuleDiagnostics()
	ws := s.workspace()
	if ws == nil {
		return nil
	}
	// A save inside a graph-known non-workspace package (GOROOT/module-cache
	// — see handleDidOpen's doc) needs neither an Engine recheck nor
	// reindexing: dependency source outside the workspace is never a facts
	// index root (internal/index/scheduler.go's doc), and navigation for it
	// is served by ws.depProvider, not ws.engine.
	if _, ok := ws.nonWorkspacePackageForFile(path); ok {
		return nil
	}
	ws.engine.Invalidate(filepath.Dir(path))

	pkgPath, ok := s.pkgPathForFile(path)
	if !ok {
		return nil
	}
	s.written.mark(pkgPath)
	// Until the reindex below, or a later one, has read it, unless the save
	// changed nothing its importers see.
	s.markOutdated(ctx, pkgPath, path)
	idx := s.idx.Load()
	if idx == nil {
		s.markDirty(pkgPath)
		if s.indexGivenUp.Load() {
			// No reindex is going to tell the importers.
			s.discardDerived(ws, ws.snap.ClosureUnits(pkgPath))
		}
		// Re-read s.idx: openIndexAfterBuild may have installed it and
		// already drained the dirty set in the window between our own Load
		// above and markDirty just now, in which case this save's pkgPath
		// would otherwise sit unindexed until some unrelated later change
		// happens to drain it again. If that race did happen, idx is
		// non-nil here, and draining ourselves closes the gap; if it
		// didn't, this is simply nil again and openIndexAfterBuild's own
		// eventual drainDirty call picks pkgPath up as usual. Either way
		// this is at most a harmless duplicate reindex, never a lost one.
		if idx = s.idx.Load(); idx != nil {
			s.spawn(func(ctx context.Context) {
				s.idxMu.Lock()
				defer s.idxMu.Unlock()
				s.drainDirty(ctx, ws)
			})
		}
		return nil
	}
	// This reindex is detached from the notification that triggered it (it
	// can run well past handleDidSave's own return), so it must not use a
	// per-notification ctx or an unbounded context.Background(): s.rpc.Go
	// binds it to the session's own lifetime instead — canceled once Serve
	// returns — and tracks it via Serve's own wg, so shutdown waits
	// (briefly) for it to finish or notice cancellation, rather than
	// abandoning it mid-write.
	s.spawn(func(ctx context.Context) { _ = s.reindexIfStillCurrent(ctx, ws, idx, pkgPath) })
	return nil
}

// markDirty records pkgPath as saved while no facts index was available
// (see handleDidSave), pending reindex once one becomes available (see
// drainDirty).
func (s *Server) markDirty(pkgPath string) {
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	if s.dirtyPkgs == nil {
		s.dirtyPkgs = make(map[string]bool)
	}
	s.dirtyPkgs[pkgPath] = true
}

// takeDirty returns every package path recorded via markDirty since the
// last takeDirty call, clearing the set.
func (s *Server) takeDirty() []string {
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	if len(s.dirtyPkgs) == 0 {
		return nil
	}
	pkgs := make([]string, 0, len(s.dirtyPkgs))
	for p := range s.dirtyPkgs {
		pkgs = append(pkgs, p)
	}
	s.dirtyPkgs = nil
	return pkgs
}

// drainDirty reindexes every package markDirty recorded while the facts
// index was unavailable, if it is available now — a no-op if s.idx is
// still nil, or if nothing is dirty. Called from two places that can each
// observe s.idx transition from nil to installed: openIndexAfterBuild,
// right after installing a freshly built index, and handleDidSave itself,
// when a save's own idx.Load() raced that installation (see its doc). Both
// ultimately drain the same underlying set, so a call from both in that
// race window just reindexes the same package(s) twice — extra work, never
// a lost save.
//
// s.idxMu must be held: it keeps the database open.
func (s *Server) drainDirty(ctx context.Context, ws *workspace) {
	idx := s.idx.Load()
	if idx == nil {
		return
	}
	for _, pkgPath := range s.takeDirty() {
		_ = s.reindex(ctx, ws, idx, pkgPath)
	}
}

// handleDidClose stops tracking the document's overlay content (its
// package falls back to on-disk content on the next check) and, if this
// server still has diagnostics published for it, clears them.
//
// publishDiagnostics only ever considers currently open files (see its own
// doc), so once path's overlay is gone here, no future recheck of its
// package will ever include path in the file set it publishes for again on
// its own — even once the package is next rechecked for an unrelated
// reason. Without this, whatever was last shown for path sits in the
// client's Problems panel indefinitely, regardless of whether it is still
// accurate: unsaved edits discarded by the close may have been the only
// reason it had diagnostics at all.
func (s *Server) handleDidClose(_ context.Context, params json.RawMessage) error {
	var p protocol.DidCloseTextDocumentParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	path := p.TextDocument.URI.FsPath()
	unsavedContent := s.differsFromDisk(path)
	s.overlay.DidClose(&p)
	s.symbolsChanged(path)
	s.editorChanged(path)
	s.answers.drop(path)
	if unsavedContent {
		// The index may have been built from what is being discarded.
		s.reindexPackageOf(path)
	}
	// Discarding unsaved declarations restores what the package's other
	// open files and its importers are checked against.
	if ws := s.workspace(); s.unsaved.update(path) && ws != nil {
		if dir := filepath.Dir(path); len(s.overlay.OpenFilesInDir(dir)) > 0 {
			ws.engine.Invalidate(dir)
		}
		s.recheckImporters(ws, path)
	}
	if ws := s.workspace(); ws != nil {
		if dir := filepath.Dir(path); len(s.overlay.OpenFilesInDir(dir)) == 0 {
			ws.engine.DropPrevious(dir)
		}
		s.republishPackageClauses(ws, path)
	}
	// Under publishMu, so an analysis finishing now cannot publish after the
	// release.
	s.analyzers.publishMu.Lock()
	defer s.analyzers.publishMu.Unlock()
	if released := s.analyzers.closed(path); len(released) > 0 {
		s.releaseDiagnostics(released)
	} else if ws := s.workspace(); ws != nil {
		// Its package goes on speaking for the file, and the recheck takes
		// back what only an open file shows.
		ws.engine.Invalidate(filepath.Dir(path))
	}
	// Withdraws what only the module diagnostics published, unless the index is
	// about to replace the list with one that says the same.
	if !s.handsClausesToIndex(path) {
		s.republishDiagnostics(path)
	}
	// What was discarded, or is no longer open, is for the closed recheck.
	s.invalidateClosedRecheck()
	return nil
}

// differsFromDisk reports whether the content held for the open file at path
// is not what its file holds.
func (s *Server) differsFromDisk(path string) bool {
	held, err := s.overlay.ReadFile(path)
	if err != nil {
		return false
	}
	onDisk, err := os.ReadFile(filepath.Clean(path))
	return err != nil || !bytes.Equal(held, onDisk)
}

// reindexPackageOf brings the index up to date for the package of path, in the
// background.
func (s *Server) reindexPackageOf(path string) {
	ws, idx := s.workspace(), s.idx.Load()
	if ws == nil || idx == nil {
		return
	}
	pkgPath, ok := s.pkgPathForFile(path)
	if !ok {
		return
	}
	s.spawn(func(ctx context.Context) { _ = s.reindexIfStillCurrent(ctx, ws, idx, pkgPath) })
}

// clearDiagnosticsForClosedFile republishes an empty diagnostic list for
// path if s.diagFiles still credits some package with having published
// diagnostics for it (see publishDiagnostics), a no-op otherwise.
func (s *Server) clearDiagnosticsForClosedFile(path string) {
	s.diagMu.Lock()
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
	s.diagMu.Unlock()
	if found {
		s.notifyDiagnostics(path, nil)
	}
}

// beginReindex registers a detached reindex attempt against idx, reporting
// ok=false (nothing registered) if idx's own database is no longer the one
// s.idx currently points at. Guarded end-to-end by s.idxMu — the same lock
// revalidateIndex's rebuild branch (indexer.go) holds across its own
// Store(nil)/reindexWG.Wait()/Close() sequence — so the two can never
// interleave: either this call's check-and-register happens entirely before
// that rebuild's Store(nil) (in which case its later Wait() correctly
// blocks on the registration this call just made, and Close() cannot run
// until the matching Done() below), or entirely after it (in which case
// s.idx.Load() already disagrees with idx, and this correctly reports
// ok=false instead of registering against a database about to be closed).
// There is no window in between where a registration could land after
// Wait() has already decided to return.
//
// The comparison is idx.db against s.idx.Load()'s own db, not the whole
// *indexState pointer: setWorkspace also replaces s.idx with a fresh
// *indexState wrapping the SAME db (only its resolver refreshed against a
// new graph snapshot) on every ordinary workspace reload, which must not be
// mistaken for the database itself having been closed.
func (s *Server) beginReindex(idx *indexState) bool {
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	cur := s.idx.Load()
	if cur == nil || cur.db != idx.db {
		return false
	}
	s.reindexWG.Add(1)
	return true
}

// reindexIfStillCurrent runs reindex against idx only if beginReindex
// confirms idx's own database is still current, bailing out otherwise
// without ever attempting a write against it. Both selfHealFactsIfStale and
// handleDidSave dispatch their background reindex through this rather than
// calling reindex directly: idx is captured well before this actually runs
// (s.rpc.Go's own goroutine-scheduling delay, plus reindex's own
// type-checking time), during which revalidateIndex's rebuild branch can
// close idx.db out from under a dispatch that raced it — neither
// selfHealFactsIfStale nor handleDidSave holds s.idxMu while dispatching,
// deliberately, so a save or open is never blocked behind a concurrent
// rebuild; only this call's own brief registration step does.
//
// Bailing out here can never silently drop a repair still needed:
// index.PackageChanged (selfHealFactsIfStale) and index.RevalidateStale
// (revalidateIndex) both re-derive pkgPath's staleness from its on-disk
// content against whatever db ends up current, independent of whether this
// particular write ran — the very rebuild that closed idx.db already
// re-type-checks pkgPath fresh, and a revalidateIndex pass against whatever
// index is open next catches it otherwise. A bailed-out reindex is
// therefore redundant work skipped, never a permanently lost fix. Reports
// nil in that case too, for the same reason: reindex itself already treats
// its own equivalent bail-out (reindexDBClosedUnderfoot) as no failure.
func (s *Server) reindexIfStillCurrent(ctx context.Context, ws *workspace, idx *indexState, pkgPath string) error {
	if !s.beginReindex(idx) {
		return nil
	}
	defer s.reindexWG.Done()
	return s.reindex(ctx, ws, idx, pkgPath)
}

// reindexDBClosedUnderfoot reports whether err — a failure from
// index.Reindex's own persist step — means idx.db was closed while this
// call was still running, rather than any other write failure. reindexWG
// (see beginReindex) makes this unreachable for the one Close call site
// this package fully controls (revalidateIndex's rebuild branch, indexer.go),
// but idx.db is an ordinary *store.DB a caller outside this package's
// control could also close directly — a test harness that owns the same db
// handle newTestServer wired into s.idx being the concrete case this guards
// against, closing it via t.Cleanup with no knowledge of a self-heal
// dispatch racing it. reindex treats this outcome exactly like reindexIfStillCurrent's
// own bail-out: silently redundant, never a lost repair (see its doc).
func reindexDBClosedUnderfoot(err error) bool {
	return errors.Is(err, bolterrors.ErrDatabaseNotOpen)
}

// reindex re-type-checks pkgPath (and, if its export data changed, its
// reverse-dependency closure) and persists the result to idx.db. It reads
// the files on disk, never the editor's buffers: queries read unsaved content
// from its check instead (see withUnsaved), and importers read the export data
// long after an unsaved buffer is gone. On success, it
// also drops pkgPath and every reverse-dependency-closure hop
// Reindex actually reprocessed (Stats.Changed) from the check engine's
// persistent dependency cache, from ws.engine's own per-unit cache, and from
// idx.resolver's own export-data cache, so a later recheck of an open
// file — or a later cross-reference query, e.g. Go to Implementation —
// re-decodes freshly written export data instead of reusing a *types.Package
// decoded from what was on disk before this save (see xref.Resolver.Invalidate's
// doc for why that reuse would otherwise happen silently, and
// check.Engine.InvalidateDependency's doc for why ws.engine's own cache
// needs the identical treatment: its content-hash cache hit test only ever
// looks at a unit's OWN files, so a dependency's export data changing
// underneath it leaves a hit indefinitely stale otherwise). Narrowing to
// Stats.Changed instead of the whole closure Reindex walked is sound: a hop
// Reindex skipped had a combined blob key that provably matched what db
// already had, so its export data provably did not change either — the same
// guarantee unchangedOutcome already relies on inside Reindex itself. If
// Stats.Changed comes back empty (Reindex found pkgPath itself
// byte-identical too), fall back to invalidating pkgPath alone: the overlay
// content this save just wrote may still differ from what was on disk when
// Reindex's own trustStat check ran.
//
// The returned error is nil on success or on reindexDBClosedUnderfoot's own
// benign bail-out, and non-nil for every other failure — logged here either
// way, so this package's own two fire-and-forget callers (handleDidSave's
// s.rpc.Go dispatch, drainDirty's loop) can keep ignoring it exactly as
// before, while repairIndexPackagesLocked (indexer.go), which cannot afford
// to drop a self-heal failure silently, uses it to report the failure to
// the client instead of only to this log.
func (s *Server) reindex(ctx context.Context, ws *workspace, idx *indexState, pkgPath string) error {
	return s.reindexPackages(ctx, ws, idx, []string{pkgPath}, nil)
}

// reindexPackages is reindex for several packages changed at once, which
// publishes what each package they affect turns out to hold as soon as it has
// been checked. failed, if not nil, is called with each that could not be.
func (s *Server) reindexPackages(ctx context.Context, ws *workspace, idx *indexState, pkgPaths []string, failed func(pkgPath string)) error {
	// What an unsaved edit breaks is relative to what is saved.
	defer s.invalidateClosedRecheck()
	// Even a failed run may have dropped what was recorded.
	defer s.publishIndexDiagnostics()
	// The index holds what is saved.
	saved := ws.snap.Saved()
	progress := s.startReindexProgress(index.Affected(saved, pkgPaths))
	defer progress.end()
	// An event later than this may be of a state the run does not read.
	upTo := s.pending.latest()
	// Nothing else is coming to read what of pkgPaths this run does not.
	defer s.pending.fail(upTo, func(pkgPath string) bool { return slices.Contains(pkgPaths, pkgPath) })
	var read []string
	opts := &index.Options{RelativePaths: RelativeIndexPaths(ws.root), DepCAS: s.depExportCAS, Checked: func(pkgPath string, err error) {
		switch {
		case err == nil:
			read = append(read, pkgPath)
		case failed != nil:
			failed(pkgPath)
		}
		progress.checked(pkgPath)
	}}
	stats, err := index.ReindexPackages(ctx, saved, idx.db, idx.cas, pkgPaths, diskReadFile, opts)
	if err != nil {
		if reindexDBClosedUnderfoot(err) {
			return nil
		}
		s.logger.Printf("server: reindex %s%s: %v", pkgPaths[0], others(pkgPaths), err)
	}
	changed := stats.Changed
	if len(changed) == 0 {
		if err != nil {
			return err
		}
		changed = pkgPaths
	}
	ws.depCache.invalidate(changed)
	importers := closureDirs(ws, withImporters(ws.snap, changed))
	ws.rootFallback.Forget(importers)
	// After what was decoded from the old records is gone, and before the
	// rechecks below.
	s.pending.done(upTo, read)
	for _, path := range s.overlay.OpenFiles() {
		if pkg, ok := s.pkgPathForFile(path); ok && slices.Contains(changed, pkg) {
			s.unsaved.reindexed(path)
		}
	}
	dirs := closureDirs(ws, changed)
	s.analyzers.dependenciesChanged(dirs)
	ws.engine.InvalidateDependency(dirs)
	// The importers left as they were are not checked again.
	s.analyzers.reanalyze(importers)
	idx.resolver.Invalidate(changed)
	return err
}

// others says how many packages a log line naming the first of pkgPaths left
// out.
func others(pkgPaths []string) string {
	if len(pkgPaths) < 2 {
		return ""
	}
	return fmt.Sprintf(" and %d more", len(pkgPaths)-1)
}

// withImporters returns paths and every package importing one of them.
func withImporters(snap *graph.Snapshot, paths []string) []string {
	seen := make(map[string]bool, len(paths))
	var all []string
	for _, path := range paths {
		if seen[path] {
			continue // its importers are in already
		}
		for _, p := range snap.ClosureUnits(path) {
			if !seen[p] {
				seen[p] = true
				all = append(all, p)
			}
		}
	}
	return all
}

// closureDirs resolves each of pkgPaths (Stats.Changed, see reindex) to its
// package directory via ws.snap, for ws.engine.InvalidateDependency — Engine
// itself keys its cache by directory, not import path. A pkgPath ws.snap no
// longer recognizes (removed from the workspace since Reindex last read it,
// vanishingly unlikely within one reindex call but not provably impossible)
// is silently skipped: ws.engine can hold nothing cached under a directory
// it was never told about in the first place.
func closureDirs(ws *workspace, pkgPaths []string) []string {
	dirs := make([]string, 0, len(pkgPaths))
	for _, pkgPath := range pkgPaths {
		if pkg, ok := ws.snap.Package(pkgPath); ok {
			dirs = append(dirs, pkg.Dir)
		}
	}
	return dirs
}
