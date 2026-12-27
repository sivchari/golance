package server

// This file keeps the loaded workspace and its facts index in step with the
// configuration they were built under. The invariant: whenever s.idx is
// set, it was built under s.ws's own configuration. It holds because a
// configuration switch replaces the workspace and drops the index under
// s.idxMu, and every index is installed under s.idxMu from the workspace
// current at that moment.

import (
	"context"
	"path/filepath"
	"sync"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
)

// workspacePatterns expands the default load pattern into the ones opts'
// workspace needs (see graph.WorkspacePatterns); any other patterns are kept.
func workspacePatterns(ctx context.Context, opts graph.Options, patterns []string) []string {
	if len(patterns) == 1 && patterns[0] == allPackagesPattern {
		return graph.WorkspacePatterns(ctx, opts)
	}
	return patterns
}

// graphLoads lets the go and git commands a session runs to learn its import
// graph be killed together.
type graphLoads struct {
	mu sync.Mutex
	// ctx is what the commands begun since the last stop run under, nil
	// before the first.
	ctx    context.Context
	cancel context.CancelFunc
}

// under returns what a command beginning now runs under, which ends with
// session or at the next stop.
func (l *graphLoads) under(session context.Context) context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx == nil || l.ctx.Err() != nil {
		l.ctx, l.cancel = context.WithCancel(session)
	}
	return l.ctx
}

// stop kills the commands under way, whose work then begins again. It is for
// when the settings or the module files they read have changed, which is also
// what ends a command that never would: nothing else does, so that a load that
// is getting somewhere is not thrown away.
func (l *graphLoads) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		l.cancel()
	}
}

// runLoad runs load until it ends without having been stopped, reporting false
// if s's session ends instead. load reads what it loads from each time.
func (s *Server) runLoad(load func(ctx context.Context)) bool {
	for {
		ctx := s.loads.under(s.context())
		load(ctx)
		switch {
		case s.context().Err() != nil:
			return false
		case ctx.Err() == nil:
			return true
		}
	}
}

// reloadForConfig reloads the workspace after the load configuration changed.
// A workspace whose initial load failed is loaded from scratch instead, the
// new configuration being a likely fix.
func (s *Server) reloadForConfig(ctx context.Context) {
	ws := s.waitWorkspace(ctx)
	if ws == nil {
		s.restartFailedLoad()
		return
	}
	if ws.snap.ConfigKey() == s.desiredConfigKey() {
		return
	}
	s.revalidateGraph(graph.Options{Dir: ws.root, Offline: s.opts.Offline}, []string{allPackagesPattern})
}

// installSnapshot makes snap the current workspace. If it was loaded under a
// different configuration or Go toolchain than the current one, the facts
// index, which describes that other one, is closed first and switched reports
// true: the caller must then open or build the new one (buildIndex).
func (s *Server) installSnapshot(root string, snap *graph.Snapshot) (switched bool) {
	old := s.workspace()
	if old == nil || old.snap.ConfigKey() == snap.ConfigKey() && old.snap.Toolchain().ID() == snap.Toolchain().ID() {
		s.setWorkspace(root, snap)
		return false
	}
	// An index build still running for the old configuration would hold
	// idxMu until it finished, only to be thrown away.
	s.configSwitching.Store(true)
	s.cancelIndexBuild()
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	s.configSwitching.Store(false)
	// An index is about to be built for the new configuration. Begun before the
	// old one is dropped, so that no query finds neither.
	s.status.enter(indexRebuilding)
	s.dropIndexLocked()
	s.setWorkspace(root, snap)
	return true
}

// dropIndexLocked closes the facts index, if one is open. s.idxMu must be
// held.
func (s *Server) dropIndexLocked() {
	idx := s.idx.Load()
	if idx == nil {
		return
	}
	s.idx.Store(nil)
	s.indexDiags.verified.Store(false)
	s.dropUnsavedReports()
	// Wait for every detached reindex already registered against idx
	// (documentsync.go's beginReindex/reindexIfStillCurrent) to finish its
	// own write before closing the database out from under it. Nothing can
	// register meanwhile: beginReindex also requires s.idxMu.
	s.reindexWG.Wait()
	if err := idx.db.Close(); err != nil {
		s.logger.Printf("golance: close index: %v", err)
	}
}

// buildIndex gives the current workspace its facts index: the one on disk if
// it can be opened, a new build otherwise.
func (s *Server) buildIndex(ctx context.Context, root string) {
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	if s.idx.Load() != nil {
		s.status.arrived()
		return
	}
	if idx, ok := s.tryWarmOpen(root); ok {
		s.installWarmIndex(idx)
		return
	}
	// A build takes too long to hold queries for.
	s.status.enter(indexBuilding)
	s.buildOpenClosures(ctx)
	s.buildIndexLocked(ctx, root, false)
}

// setBuildCancel records how to cancel the index build now running; nil when
// none is.
func (s *Server) setBuildCancel(cancel context.CancelFunc) {
	s.buildCancelMu.Lock()
	defer s.buildCancelMu.Unlock()
	s.buildCancel = cancel
}

// cancelIndexBuild cancels the index build now running, if any.
func (s *Server) cancelIndexBuild() {
	s.buildCancelMu.Lock()
	defer s.buildCancelMu.Unlock()
	if s.buildCancel != nil {
		s.buildCancel()
	}
}

// loadFailed reports a failed reload. A failure to apply new settings is
// shown to the user, who would otherwise keep seeing the old ones' results
// without knowing why.
func (s *Server) loadFailed(opts graph.Options, err error) {
	s.logger.Printf("server: reload import graph: %v", err)
	if ws := s.workspace(); ws != nil && ws.snap.ConfigKey() != opts.ConfigKey() {
		s.showMessage(protocol.MessageTypeWarning, "golance: could not load the workspace with the new settings, keeping the previous ones: "+err.Error())
	}
}

// recheckOpenFiles schedules a recheck of every open workspace file against a
// newly built check engine, which knows nothing of them yet.
func (s *Server) recheckOpenFiles(ws *workspace) {
	for _, path := range s.openFiles() {
		s.focusAndCheck(ws, path)
	}
}

// recheckNewlyCovered schedules diagnostics for the open files whose package
// ws's graph has and old's did not, such as those of a module a go.work has
// just brought in.
func (s *Server) recheckNewlyCovered(old, ws *workspace) {
	for _, path := range s.openFiles() {
		dir := filepath.Dir(path)
		if old.snap.PackageOfDir(dir) == "" && ws.snap.PackageOfDir(dir) != "" {
			s.focusAndCheck(ws, path)
		}
	}
}

// focusAndCheck keeps path's package resident in ws's check engine and
// schedules its diagnostics, unless it is not Go source or a dependency file,
// which have none.
func (s *Server) focusAndCheck(ws *workspace, path string) {
	if s.kindOf(path) != kindGo {
		return
	}
	if _, ok := ws.nonWorkspacePackageForFile(path); ok {
		return
	}
	ws.engine.SetFocus(path)
	ws.engine.Invalidate(filepath.Dir(path))
	s.republishPackageClauses(ws, path)
}
