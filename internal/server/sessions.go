package server

// This file keeps one session per module the client has files open in, as
// gopls keeps one view per go.mod or go.work. Each session is a Server with
// its own import graph, check engine, facts index and watcher state; the
// primary one (returned by New) also holds what belongs to the connection:
// the client's settings and capabilities. The overlay, the RPC server and the
// dependency export store are shared.
//
// The primary loads the opened root. Any other module is loaded when one of
// its files is first opened (or a workspace folder names it) and released
// once all its files have been closed for a while.

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// defaultSessionIdleTimeout is how long a module's session outlives its last
// open file (see Options.SessionIdleTimeout).
const defaultSessionIdleTimeout = 5 * time.Minute

// sessionSet is the sessions of one client connection.
type sessionSet struct {
	primary *Server

	mu sync.Mutex
	// root is the opened root and rootKey what the primary loads for it, zero
	// for a root in no module. Until "initialize" sets them, every file
	// belongs to the primary.
	root      string
	rootKey   sessionKey
	rootKnown bool
	// releasing counts releases in progress.
	releasing sync.WaitGroup
	// indexing admits one indexer subprocess at a time among the sessions
	// other than the primary, which never waits: opening another module must
	// not delay the opened root.
	indexing chan struct{}
	others   map[sessionKey]*Server
	// docs maps an open document to the session it was opened in.
	docs map[string]*Server
	// folders holds the sessions a workspace folder asked for, which stay
	// loaded with no open file.
	folders map[string]sessionKey
	closed  bool
}

func newSessionSet(primary *Server) *sessionSet {
	return &sessionSet{
		primary:  primary,
		others:   make(map[sessionKey]*Server),
		docs:     make(map[string]*Server),
		folders:  make(map[string]sessionKey),
		indexing: make(chan struct{}, 1),
	}
}

// acquireIndexSlot waits for s's turn to run the indexer, and returns how to
// give it up, ok=false if ctx is done first.
func (s *Server) acquireIndexSlot(ctx context.Context) (release func(), ok bool) {
	if s == s.primary() {
		return func() {}, true
	}
	select {
	case s.set.indexing <- struct{}{}:
		return func() { <-s.set.indexing }, true
	case <-ctx.Done():
		return nil, false
	}
}

// maxIndexerProcs bounds the indexers' parallelism where the environment does
// not set it: memory grows with the packages checked at once, and past this the
// build gets no faster.
const maxIndexerProcs = 7

// indexerProcs returns the GOMAXPROCS of s's indexer subprocess: the one the
// environment sets, or else what leaves a processor for the server itself, up
// to maxIndexerProcs. Another module's takes half, as it may run beside the
// primary's.
func (s *Server) indexerProcs() int {
	procs, half := min(runtime.NumCPU()-1, maxIndexerProcs), min(runtime.NumCPU()/2, maxIndexerProcs/2)
	if set, err := strconv.Atoi(os.Getenv("GOMAXPROCS")); err == nil && set > 0 {
		procs, half = set, set/2
	}
	if s != s.primary() {
		procs = half
	}
	return max(1, procs)
}

// primary returns the session holding the connection's state.
func (s *Server) primary() *Server {
	if s.set != nil {
		return s.set.primary
	}
	return s
}

// sessions returns every loaded session, the primary first.
func (s *Server) sessions() []*Server {
	if s.set == nil {
		return []*Server{s}
	}
	return s.set.all()
}

func (set *sessionSet) all() []*Server {
	set.mu.Lock()
	defer set.mu.Unlock()
	out := make([]*Server, 0, len(set.others)+1)
	for _, o := range set.others {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b *Server) int { return cmp.Compare(a.key.root, b.key.root) })
	return append([]*Server{set.primary}, out...)
}

// context returns the context bounding s's background work.
func (s *Server) context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return s.rpc.Context()
}

// spawn runs f in the background for as long as s lives: the connection for
// the primary, until release for any other session.
//
// It reports whether it started f, which it does not once s is released or the
// connection is ending. A caller with others waiting for f, or that has
// recorded it as under way, must then undo that.
func (s *Server) spawn(f func(context.Context)) (started bool) {
	if s.ctx == nil {
		return s.rpc.Go(f)
	}
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.released {
		return false
	}
	s.bg.Add(1)
	started = s.rpc.Go(func(context.Context) {
		defer s.bg.Done()
		f(s.ctx)
	})
	if !started {
		s.bg.Done()
	}
	return started
}

// shutdown stops everything a session other than the primary started and
// closes its index.
func (s *Server) shutdown() {
	s.bgMu.Lock()
	s.released = true
	s.bgMu.Unlock()
	s.cancel()
	s.stopModuleDiagnostics()
	s.watch.Stop()
	s.cancelIndexBuild()
	s.bg.Wait()
	// An analysis reads the workspace's engine, so it ends before it.
	s.closeDocumentsAndAnalyzers()
	if ws := s.workspace(); ws != nil {
		ws.engine.Stop()
		ws.engine.Wait()
		ws.rootFallback.Stop()
		ws.rootFallback.Wait()
	}
	s.closePrivateIndex()
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	s.dropIndexLocked()
}

// clearDiagnostics withdraws every diagnostic s has published.
func (s *Server) clearDiagnostics() {
	s.clearIndexDiagnostics()
	s.diagMu.Lock()
	published := s.diagFiles
	s.diagFiles = make(map[string]map[string]bool)
	s.syntaxOnly = nil
	s.diagMu.Unlock()
	for _, files := range published {
		for path := range files {
			s.notifyDiagnostics(path, nil)
		}
	}
	s.modules.mu.Lock()
	clear(s.modules.tidy)
	clear(s.modules.upgrades)
	clear(s.modules.vulns)
	s.modules.mu.Unlock()
	for _, path := range s.reportedFiles() {
		s.republishDiagnostics(path)
	}
}

// openFiles returns the open documents s owns. One not opened through the
// set belongs to the primary.
func (s *Server) openFiles() []string {
	if s.overlay == nil {
		return nil // a Server not built by New has no documents
	}
	all := s.overlay.OpenFiles()
	if s.set == nil {
		return all
	}
	s.set.mu.Lock()
	defer s.set.mu.Unlock()
	return slices.DeleteFunc(all, func(path string) bool { return s.set.ownerLocked(path) != s })
}

// ownerLocked returns the session the document at path is open in. set.mu
// must be held.
func (set *sessionSet) ownerLocked(path string) *Server {
	if s, ok := set.docs[path]; ok {
		return s
	}
	return set.primary
}

// ownedElsewhere reports whether path is open in a session other than s.
func (s *Server) ownedElsewhere(path string) bool {
	if s.set == nil {
		return false
	}
	s.set.mu.Lock()
	defer s.set.mu.Unlock()
	owner, open := s.set.docs[path]
	return open && owner != s
}

// single reports whether the primary is the only session.
func (set *sessionSet) single() bool {
	set.mu.Lock()
	defer set.mu.Unlock()
	return len(set.others) == 0
}

// setRoot records what the primary loads.
func (set *sessionSet) setRoot(root string, key sessionKey) {
	set.mu.Lock()
	defer set.mu.Unlock()
	set.root, set.rootKey, set.rootKnown = root, key, true
}

// knowing returns the first session whose import graph has a package in dir,
// else the primary. It places dependency files, which belong to no module of
// the workspace.
func (set *sessionSet) knowing(dir string) *Server {
	for _, s := range set.all() {
		if ws := s.workspace(); ws != nil && ws.dirToPkg[dir] != "" {
			return s
		}
	}
	return set.primary
}

// open returns the session owning the document at path, creating it for a
// module nothing was opened in before, and records the document as open.
func (set *sessionSet) open(path string) *Server {
	key, needed, dependency := set.primary.ownerOf(path)
	var sess *Server
	if dependency != "" {
		sess = set.knowing(dependency)
	}

	set.mu.Lock()
	defer set.mu.Unlock()
	if needed {
		sess = set.sessionLocked(key)
	}
	if sess == nil {
		sess = set.primary
	}
	set.docs[path] = sess
	sess.stopIdleTimerLocked()
	return sess
}

// ownerOf decides where path belongs: needed reports a module session other
// than the primary (key), dependency is path's directory for a file of the
// toolchain or module cache, and neither means the primary.
func (s *Server) ownerOf(path string) (key sessionKey, needed bool, dependency string) {
	dir := filepath.Dir(path)
	key, ok := documentKey(path, s.goworkSetting())
	if !ok {
		return sessionKey{}, false, ""
	}
	s.set.mu.Lock()
	rootKey, rootKnown := s.set.rootKey, s.set.rootKnown
	s.set.mu.Unlock()
	if !rootKnown || key == rootKey {
		return sessionKey{}, false, ""
	}
	var env map[string]string
	if load := s.config.load.Load(); load != nil {
		env = load.Env
	}
	if isToolchainOrModCache(dir, env) {
		return sessionKey{}, false, dir
	}
	return key, true, ""
}

// sessionLocked returns key's session, creating and loading it if needed.
// set.mu must be held. It returns nil once the set is closed.
func (set *sessionSet) sessionLocked(key sessionKey) *Server {
	if s, ok := set.others[key]; ok {
		return s
	}
	if set.closed {
		return nil
	}
	p := set.primary
	s := &Server{
		opts:      p.opts,
		logger:    p.logger,
		rpc:       p.rpc,
		overlay:   p.overlay,
		set:       set,
		key:       key,
		diagFiles: make(map[string]map[string]bool),
		sessionID: newSessionID(),
		wsReady:   make(chan struct{}),

		depExportCAS: p.depExportCAS,
		files:        p.files,

		calleeWait:       p.calleeWait,
		repairWait:       p.repairWait,
		planRefactorings: p.planRefactorings,
		loadPackage:      p.loadPackage,

		// Shared, so that the user is warned once.
		newerGo: p.newerGo,
	}
	s.unsaved = newUnsavedAPI(s.overlay)
	s.moduleVersions.Stat = s.files.Stat
	s.analyzers = newAnalyzerScheduler(s)
	s.imports = newImportResolver(s)
	// The limit on concurrent analyses is the server's, not each module's.
	s.analyzers.slots, s.analyzers.quiet = p.analyzers.slots, p.analyzers.quiet
	s.ctx, s.cancel = context.WithCancel(p.rpc.Context())
	s.watch = newWatchDebouncer(p.opts.WatchDebounce, s.revalidateWorkspace)
	s.watchFP = newWatchFingerprints()
	set.others[key] = s
	p.logger.Printf("golance: loading module %s", key.root)
	s.loadInBackground(key.root)
	s.spawn(func(context.Context) { s.cleanupOrphanedPrivateIndexes(key.root) })
	return s
}

// sessionFor returns the session a request about path goes to: the one path
// is open in, else the loaded one that owns it, else the primary. It never
// loads a module.
func (set *sessionSet) sessionFor(path string) *Server {
	set.mu.Lock()
	s, open := set.docs[path]
	others := len(set.others)
	set.mu.Unlock()
	if open {
		return s
	}
	if others == 0 {
		return set.primary
	}
	key, needed, dependency := set.primary.ownerOf(path)
	if dependency != "" {
		return set.knowing(dependency)
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	if o, ok := set.others[key]; needed && ok {
		return o
	}
	return set.primary
}

// close records that the document at path was closed, and arms the release of
// a session left with none.
func (set *sessionSet) close(path string) {
	set.mu.Lock()
	defer set.mu.Unlock()
	s, ok := set.docs[path]
	if !ok {
		return
	}
	delete(set.docs, path)
	set.armIdleLocked(s)
}

// inUseLocked reports whether s must stay loaded. set.mu must be held.
func (set *sessionSet) inUseLocked(s *Server) bool {
	for _, key := range set.folders {
		if key == s.key {
			return true
		}
	}
	for _, open := range set.docs {
		if open == s {
			return true
		}
	}
	return false
}

// armIdleLocked schedules s's release if nothing keeps it loaded. set.mu must
// be held.
func (set *sessionSet) armIdleLocked(s *Server) {
	delay := cmp.Or(s.opts.SessionIdleTimeout, defaultSessionIdleTimeout)
	if s == set.primary || delay < 0 || set.inUseLocked(s) {
		return
	}
	s.stopIdleTimerLocked()
	s.idleTimer = time.AfterFunc(delay, func() { set.release(s) })
}

// stopIdleTimerLocked cancels a scheduled release. The set's mutex must be
// held.
func (s *Server) stopIdleTimerLocked() {
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

// release unloads s if it is still unused.
func (set *sessionSet) release(s *Server) {
	set.mu.Lock()
	if set.others[s.key] != s || set.inUseLocked(s) {
		set.mu.Unlock()
		return
	}
	delete(set.others, s.key)
	// Added under the lock that shutdownAll reads closed under, so a release
	// in progress is always waited for.
	set.releasing.Add(1)
	set.mu.Unlock()
	defer set.releasing.Done()

	set.primary.logger.Printf("golance: releasing module %s", s.key.root)
	// Closed first: an analysis finishing later would publish again.
	s.analyzers.close()
	s.clearDiagnostics()
	s.shutdown()
}

// shutdownAll releases every session but the primary, for good.
func (set *sessionSet) shutdownAll() {
	set.mu.Lock()
	set.closed = true
	others := make([]*Server, 0, len(set.others))
	for _, s := range set.others {
		s.stopIdleTimerLocked()
		others = append(others, s)
	}
	clear(set.others)
	set.mu.Unlock()
	for _, s := range others {
		s.shutdown()
	}
	set.releasing.Wait()
}

// handleSessionsWatchedFiles gives each session the watched-file events that
// concern it: every module file, the .go files it owns, and those of
// packages it imports from another module.
func (s *Server) handleSessionsWatchedFiles(ctx context.Context, params json.RawMessage) error {
	if s.set == nil {
		return s.handleDidChangeWatchedFiles(ctx, params)
	}
	var p protocol.DidChangeWatchedFilesParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	s.routeWatchedFiles(p.Changes)
	return nil
}

// routeWatchedFiles is handleSessionsWatchedFiles for events at hand.
func (s *Server) routeWatchedFiles(events []protocol.FileEvent) {
	if s.set == nil {
		s.watchedFilesChanged(events)
		return
	}
	moduleFileChanged := slices.ContainsFunc(events, func(ch protocol.FileEvent) bool { return isModuleFile(ch.URI.FsPath()) })
	if moduleFileChanged {
		// A go.mod or go.work may have appeared or gone, moving files
		// between sessions.
		s.set.rebalance()
	}
	owners := make([]*Server, len(events))
	for i, ch := range events {
		owners[i] = s.set.sessionFor(ch.URI.FsPath())
	}
	for _, sess := range s.set.all() {
		var changes []protocol.FileEvent
		for i, ch := range events {
			path := ch.URI.FsPath()
			switch {
			case isModuleFile(path) || owners[i] == sess:
				changes = append(changes, ch)
			case sess.changedDependency(ch):
				changes = append(changes, ch)
			}
		}
		if len(changes) > 0 {
			sess.watchedFilesChanged(changes)
		}
	}
}

// changedDependency refreshes what s derived from a dependency that ch, a
// change on disk in another session's module, touches. It reports whether s
// also needs its import graph reloaded for it.
func (s *Server) changedDependency(ch protocol.FileEvent) (reload bool) {
	ws := s.workspace()
	path := ch.URI.FsPath()
	if ws == nil || !strings.HasSuffix(path, ".go") {
		return false
	}
	dir := filepath.Dir(path)
	s.dependencyChanged(dir)
	pkgPath, ok := ws.dirToPkg[dir]
	if !ok {
		return false
	}
	pkg, ok := ws.snap.Package(pkgPath)
	return ok && !pkg.Root && needsGraphReload(ws, map[string]bool{dir: true}, ch)
}

// rebalance moves each open document to the session that now owns it.
func (set *sessionSet) rebalance() {
	p := set.primary
	set.mu.Lock()
	root := set.root
	docs := maps.Clone(set.docs)
	set.mu.Unlock()
	if root == "" {
		return
	}
	set.setRoot(root, rootSessionKey(root, p.goworkSetting()))
	for path, old := range docs {
		key, needed, dependency := p.ownerOf(path)
		if dependency != "" {
			continue
		}
		set.mu.Lock()
		sess := p
		if needed {
			sess = set.sessionLocked(key)
		}
		moved := sess != nil && sess != old && set.docs[path] == old
		set.mu.Unlock()
		if !moved {
			continue
		}
		old.clearDiagnosticsForClosedFile(path)
		set.mu.Lock()
		set.docs[path] = sess
		sess.stopIdleTimerLocked()
		set.armIdleLocked(old)
		set.mu.Unlock()
		if ws := sess.workspace(); ws != nil {
			sess.focusAndCheck(ws, path)
		} else {
			sess.markPendingOpen(path)
		}
	}
}

// pathOfURI returns the file path of a document URI, "" for another scheme.
func pathOfURI(u uri.URI) string {
	if u == "" || !u.IsFile() {
		return ""
	}
	return u.FsPath()
}
