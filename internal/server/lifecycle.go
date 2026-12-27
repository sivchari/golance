package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

// registerWatchedFilesTimeout bounds how long registerWatchedFiles waits for
// the client's client/registerCapability response, so a client that never
// answers (or advertised dynamicRegistration without actually honoring the
// request) cannot leak the goroutine handleInitialized starts for it.
const registerWatchedFilesTimeout = 5 * time.Second

// watchedFilesRegistrationID is the Registration.ID golance uses for its one
// workspace/didChangeWatchedFiles registration (see registerWatchedFiles).
// It is never unregistered, so this only needs to be unique among whatever
// else the client itself might register — a fixed string is fine.
const watchedFilesRegistrationID = "golance-watch-go-files"

// allPackagesPattern is the go/packages load pattern golance uses to load
// (and reload) the whole workspace's import graph.
const allPackagesPattern = "./..."

// graphLoad indirects graph.Load, called only from loadWorkspaceAsync, so a
// test can substitute a blocking (or failing) fake without needing a
// synthetic, monorepo-sized module to reproduce a slow cold-worktree load —
// see TestHandleInitialize_ReturnsBeforeGraphLoadCompletes.
var graphLoad = graph.Load

// handleInitialize resolves the workspace root from params and returns
// golance's server capabilities immediately; the import graph load and
// everything gated on it (setWorkspace, the facts-index warm-open/build/
// revalidate decision) run entirely in the background, via
// loadWorkspaceAsync.
//
// Through v0.5.0 this handler ran that whole sequence synchronously before
// responding. On a brand-new git worktree of a large monorepo that made
// "initialize" itself take as long as the import graph load — routinely
// minutes, since GOCACHE is keyed by absolute path and so starts out 100%
// cold for the new worktree's own workspace packages (see loadMode's own
// doc in internal/graph for the -export compilation cost this also
// removes) — comfortably past many editors' own initialize timeout, which
// tears the connection down with no server at all rather than a slow one.
// Every handler that needs the workspace already degrades gracefully while
// s.workspace() is nil (an empty/no-op result, e.g. handlers_langfeat.go's
// handleDocumentSymbol, or resolverOrWarn's own "index still building"
// signal for cross-reference queries); checkedFile — hover, completion,
// signature help, textDocument/definition's index-unavailable fallback,
// and every other per-position feature — additionally blocks briefly on
// waitWorkspace, bounded by the request's own ctx, so a query arriving
// during this now-longer window still gets a real answer once the load
// finishes rather than silence for its whole duration. handleDidOpen
// arriving before the workspace is ready is queued (see
// markPendingOpen/drainPendingOpens) rather than dropped.
func (s *Server) handleInitialize(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.InitializeParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, fmt.Errorf("server: initialize: unmarshal params: %w", err)
	}
	format := clientContentFormat(&p)
	s.contentFormat.Store(&format)
	s.applyInitializationOptions(p.InitializationOptions)
	s.config.pull.Store(clientSupportsConfiguration(&p))
	s.watchConfigReg.Store(clientSupportsConfigurationRegistration(&p))
	s.setCompletionClient(&p)
	s.watchDynamicReg.Store(clientSupportsWatchedFilesRegistration(&p))
	s.inlayHintRefreshSupport.Store(clientSupportsInlayHintRefresh(&p))
	s.semanticTokensRefreshSupport.Store(clientSupportsSemanticTokensRefresh(&p))
	s.codeLensRefreshSupport.Store(clientSupportsCodeLensRefresh(&p))
	s.actionClient.Store(codeActionClientFrom(&p))
	s.flatSymbols.Store(!clientOutlines(&p))
	s.foldLinesOnly.Store(clientFoldsLinesOnly(&p))
	s.tokenFilter.Store(clientTokenFilter(&p))
	root, err := rootFromInitializeParams(&p, params)
	if err != nil {
		return nil, err
	}
	rootURI := uri.File(root)
	s.config.rootURI.Store(&rootURI)
	folders := workspaceFolderPaths(&p)
	s.openRoot(root, folders)
	if len(folders) == 0 {
		folders = []string{root}
	}
	for _, folder := range folders {
		s.files.AddRoot(folder)
	}

	// See watchClientProcess's own doc for why this is needed at all (a
	// dead client's own EOF may never arrive). Bound to the session's own
	// lifetime via s.rpc.Go, same as loadWorkspaceAsync below.
	if p.ProcessID != nil {
		pid := int(*p.ProcessID)
		s.rpc.Go(func(ctx context.Context) { s.watchClientProcess(ctx, pid) })
	}

	// Bound to the session's own lifetime via s.rpc.Go — not this request's
	// own ctx, which internal/rpc.Server cancels the moment this handler
	// returns (see dispatchRequest) — and tracked by Serve's wg so shutdown
	// waits (briefly) for it instead of leaving it orphaned.
	s.loadInBackground(root)

	// Opportunistic, never blocking this request: remove any session-private
	// index files (see privateIndexDBFile) a crashed prior session left
	// behind for this root.
	s.rpc.Go(func(context.Context) { s.cleanupOrphanedPrivateIndexes(root) })

	return &protocol.InitializeResult{
		Capabilities: s.capabilities(),
		ServerInfo:   protocol.ServerInfo{Name: "golance", Version: protocol.NewOptional(Version)},
	}, nil
}

// loadInBackground loads root's workspace in the background. Where that cannot
// start, it releases those waiting for the workspace, who would otherwise wait
// until their requests end.
func (s *Server) loadInBackground(root string) {
	if !s.spawn(func(ctx context.Context) { s.loadWorkspaceAsync(ctx, root) }) {
		s.releaseWorkspaceWaiters()
	}
}

// loadWorkspaceAsync runs handleInitialize's own former synchronous body:
// load the import graph (from cache if warm, else via graphLoad), install
// it with setWorkspace, then warm-open the facts index directly if a
// database already exists (tryWarmOpen) — with a cheap in-process check
// (revalidateIndex) catching it up in the background if anything changed
// since it was last built — or build it from scratch by launching the
// indexer subprocess (buildIndex) otherwise. Either branch ends with one
// revalidateIndex pass: a cold build is not exempt from needing one, since
// per internal/index.Build's own contract an individual package's
// parse/type-check failure never changes the indexer's exit code or
// prevents the rest of the build — that package simply ends up with no
// UnitPointer ever written for it (see openIndexAfterBuild's own doc on
// surfacing that build's stderr and errors=N count). Immediately calling
// revalidateIndex against the database buildIndex just installed finds
// exactly that package "stale" (index.RevalidateStale treats a missing
// UnitPointer as changed) and repairs it in place — self-healing a
// transient failure (e.g. a package that only fails to type-check because
// a sibling package's build raced ahead of a generated file) without
// waiting for whatever external trigger (a save, a watched-file change)
// would otherwise be the first thing to ever revalidate this root. This
// cannot spin: revalidateIndex runs its repair pass exactly once per
// loadWorkspaceAsync call, never in a retry loop, so a package that fails
// deterministically is reindexed at most once more here (logged via
// reindex's own error path) and left alone — not attempted again until the
// next independent trigger revalidates the workspace, exactly as it would
// have been if it had first gone stale after a normal warm-open instead of
// during this cold build.
//
// A shared graph cache (graph.Shared — every worktree of one git repository
// reads and writes the same cache file, see graph.CacheFile) is trusted
// immediately for instant readiness even when it might reflect a different
// worktree's own file set (a different branch/commit checked out), rather
// than paying for a `go list` before this worktree's own workspace is ever
// usable at all: graph.Stale's own mtime heuristic is not a reliable
// enough staleness signal for a file shared across worktrees this way (see
// its doc), so a shared cache always additionally kicks a background
// revalidateGraph pass to self-heal, on top of (not instead of) the
// existing Stale check a private, non-shared cache still relies on alone.
func (s *Server) loadWorkspaceAsync(ctx context.Context, root string) {
	s.awaitConfiguration(ctx)
	if !s.loadInitialWorkspace(root) {
		return
	}
	s.warmStdIndex(ctx)
	s.buildIndex(ctx, root)
	s.revalidateIndex(ctx, root)

	// Opportunistic, low-priority CAS GC: see runStartupCASGC's doc. Backgrounded
	// on its own, separate from loadWorkspaceAsync's own goroutine, so an
	// unlucky worst case (many other index databases in the cache directory,
	// each paying otherDBOpenTimeout) cannot delay anything after this point.
	s.spawn(func(context.Context) { s.runStartupCASGC(root) })
}

// loadInitialWorkspace loads root's import graph, from the graph cache if it
// can, and installs it, reporting whether it succeeded.
func (s *Server) loadInitialWorkspace(root string) bool {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	loadOpts := s.configured(graph.Options{Dir: root, Offline: s.opts.Offline})
	patterns := graph.WorkspacePatterns(loadOpts)

	snap, ok := graph.LoadCacheFor(loadOpts, patterns)
	if !ok {
		var err error
		snap, err = graphLoad(loadOpts, patterns...)
		if err != nil {
			s.logger.Printf("server: initialize: load import graph: %v", err)
			// Logging alone leaves every waitWorkspace caller parked until its
			// request timeout and the client none the wiser; see
			// failWorkspaceLoad.
			s.failWorkspaceLoad(root, err)
			return false
		}
		s.warnIfUntidyGoMod(snap)
		if err := graph.SaveCache(root, patterns, loadOpts.BuildFlags, snap); err != nil {
			s.logger.Printf("server: save graph cache: %v", err)
		}
	} else if graph.Shared(root) || graph.Stale(root) {
		s.spawn(func(context.Context) { s.revalidateGraph(loadOpts, []string{allPackagesPattern}) })
	}
	// Begun before setWorkspace releases the requests waiting for it.
	s.warmOpen.begin()
	s.indexBuild.begin()
	// The index on disk may be behind what snap lists, until revalidateIndex
	// has repaired it.
	s.indexLag.fallBehind()
	s.setWorkspace(root, snap)
	s.imports.prime(s.workspace())
	return true
}

// installWarmIndex installs an index opened from disk and rechecks every
// open file: the workspace accepts requests before the index is open, and a
// package checked in that window had the cold-build gate (see
// depCacheHolder.importer) leave its uncached imports unresolved, a result
// the engine would otherwise keep serving until the file changed.
func (s *Server) installWarmIndex(idx *indexState) {
	s.warmCompare.Store(true)
	s.idx.Store(idx)
	s.indexGivenUp.Store(false)
	s.warmOpen.release() // before the recheck, which asks for the index
	s.indexBuild.release()
	if ws := s.workspace(); ws != nil {
		s.recheckOpenFilesAfterIndexReady(ws)
	}
}

// handleShutdown acknowledges the "shutdown" request. internal/rpc already
// transitions the server's lifecycle state; there is nothing else to do.
func (s *Server) handleShutdown(context.Context, json.RawMessage) (any, error) {
	return nil, nil
}

// clientContentFormat returns the format the client asks for hovers in, and
// as gopls has it for completion and signature documentation too: the first
// it lists for hover, "" if it lists none.
func clientContentFormat(p *protocol.InitializeParams) protocol.MarkupKind {
	td := p.Capabilities.TextDocument
	if td == nil || td.Hover == nil || len(td.Hover.ContentFormat) == 0 {
		return ""
	}
	return td.Hover.ContentFormat[0]
}

// clientSupportsWatchedFilesRegistration reports whether p's client
// capabilities declare workspace.didChangeWatchedFiles.dynamicRegistration:
// the LSP spec gives servers no other way to receive
// workspace/didChangeWatchedFiles notifications (there is no static
// ServerCapabilities field for it — see
// protocol.DidChangeWatchedFilesClientCapabilities's own doc), so without
// this, handleDidChangeWatchedFiles's .go tracking (see workspace.go) never
// fires for a client that requires registration.
func clientSupportsWatchedFilesRegistration(p *protocol.InitializeParams) bool {
	if p.Capabilities.Workspace == nil || p.Capabilities.Workspace.DidChangeWatchedFiles == nil {
		return false
	}
	dr := p.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration
	return dr != nil && *dr
}

// clientSupportsConfiguration reports whether p's client answers
// workspace/configuration requests.
func clientSupportsConfiguration(p *protocol.InitializeParams) bool {
	if p.Capabilities.Workspace == nil || p.Capabilities.Workspace.Configuration == nil {
		return false
	}
	return *p.Capabilities.Workspace.Configuration
}

// clientSupportsConfigurationRegistration reports whether p's client accepts
// a dynamic workspace/didChangeConfiguration registration, without which some
// clients never report a configuration change.
func clientSupportsConfigurationRegistration(p *protocol.InitializeParams) bool {
	if p.Capabilities.Workspace == nil || p.Capabilities.Workspace.DidChangeConfiguration == nil {
		return false
	}
	dr := p.Capabilities.Workspace.DidChangeConfiguration.DynamicRegistration
	return dr != nil && *dr
}

// clientOutlines reports whether p's client takes document symbols with
// their children.
func clientOutlines(p *protocol.InitializeParams) bool {
	td := p.Capabilities.TextDocument
	return td != nil && td.DocumentSymbol != nil && isTrue(td.DocumentSymbol.HierarchicalDocumentSymbolSupport)
}

// clientFoldsLinesOnly reports whether p's client capabilities declare
// textDocument.foldingRange.lineFoldingOnly.
func clientFoldsLinesOnly(p *protocol.InitializeParams) bool {
	td := p.Capabilities.TextDocument
	return td != nil && td.FoldingRange != nil && isTrue(td.FoldingRange.LineFoldingOnly)
}

// clientSupportsInlayHintRefresh reports whether p's client capabilities
// declare workspace.inlayHint.refreshSupport: without it, a
// workspace/inlayHint/refresh request (see refreshInlayHints) would be
// sending the client a request it never asked for and may not handle.
func clientSupportsInlayHintRefresh(p *protocol.InitializeParams) bool {
	if p.Capabilities.Workspace == nil || p.Capabilities.Workspace.InlayHint == nil {
		return false
	}
	rs := p.Capabilities.Workspace.InlayHint.RefreshSupport
	return rs != nil && *rs
}

// clientSupportsSemanticTokensRefresh reports whether p's client
// capabilities declare workspace.semanticTokens.refreshSupport: without it,
// a workspace/semanticTokens/refresh request (see refreshSemanticTokens)
// would be sending the client a request it never asked for and may not
// handle.
func clientSupportsSemanticTokensRefresh(p *protocol.InitializeParams) bool {
	if p.Capabilities.Workspace == nil || p.Capabilities.Workspace.SemanticTokens == nil {
		return false
	}
	rs := p.Capabilities.Workspace.SemanticTokens.RefreshSupport
	return rs != nil && *rs
}

// clientTokenFilter returns the semantic token kinds and modifiers p's client
// lists, nil if it lists no kinds and so is sent every one.
func clientTokenFilter(p *protocol.InitializeParams) *langfeat.TokenFilter {
	if p.Capabilities.TextDocument == nil {
		return nil
	}
	c := p.Capabilities.TextDocument.SemanticTokens
	if len(c.TokenTypes) == 0 {
		return nil
	}
	filter := langfeat.NewTokenFilter(c.TokenTypes, c.TokenModifiers)
	return &filter
}

// clientSupportsCodeLensRefresh reports whether p's client capabilities
// declare workspace.codeLens.refreshSupport: without it, a
// workspace/codeLens/refresh request (see refreshCodeLens) would be sending
// the client a request it never asked for and may not handle.
func clientSupportsCodeLensRefresh(p *protocol.InitializeParams) bool {
	if p.Capabilities.Workspace == nil || p.Capabilities.Workspace.CodeLens == nil {
		return false
	}
	rs := p.Capabilities.Workspace.CodeLens.RefreshSupport
	return rs != nil && *rs
}

// handleInitialized responds to the "initialized" notification — the LSP
// spec requires servers to wait for it before sending any server-initiated
// request, including client/registerCapability — by recording that the
// wait is over (s.clientInitialized; see its doc and
// workspaceReadyRefreshes) and asking the client (in the background) to
// register interest in .go and module file changes, if it declared support
// for that at "initialize" (see clientSupportsWatchedFilesRegistration). It
// also pulls the client's configuration if it can be asked for.
func (s *Server) handleInitialized(ctx context.Context, _ json.RawMessage) error {
	s.clientInitialized.Store(true)
	if s.watchDynamicReg.Load() {
		go s.registerWatchedFiles(ctx)
	}
	if s.watchConfigReg.Load() {
		go s.registerConfigurationChanges(ctx)
	}
	if s.config.pull.Load() {
		ticket := s.nextTicket()
		s.rpc.Go(func(ctx context.Context) { s.pullConfiguration(ctx, ticket) })
	}
	return nil
}

// configurationRegistrationID is the Registration.ID of golance's
// workspace/didChangeConfiguration registration.
const configurationRegistrationID = "golance-configuration"

// registerConfigurationChanges asks the client to report configuration
// changes.
func (s *Server) registerConfigurationChanges(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, registerWatchedFilesTimeout)
	defer cancel()
	params := &protocol.RegistrationParams{
		Registrations: []protocol.Registration{{
			ID:     configurationRegistrationID,
			Method: protocol.MethodWorkspaceDidChangeConfiguration,
		}},
	}
	if _, err := s.rpc.Request(ctx, protocol.MethodClientRegisterCapability, params); err != nil {
		s.logger.Printf("server: register workspace/didChangeConfiguration: %v", err)
	}
}

// registerWatchedFiles asks the client, via client/registerCapability, to
// send workspace/didChangeWatchedFiles notifications for every .go and
// module file (created, changed, or deleted) — the mechanism handleDidChangeWatchedFiles
// relies on to keep the facts index current after a git pull/branch switch
// made outside the editor (see workspace.go and watch.go). ctx is bounded by
// registerWatchedFilesTimeout so a client that never responds cannot leak
// this goroutine.
func (s *Server) registerWatchedFiles(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, registerWatchedFilesTimeout)
	defer cancel()

	globs := []string{"**/*.go", "**/go.mod", "**/go.sum", "**/go.work", "**/go.work.sum"}
	for _, ext := range s.templateExtensions() {
		globs = append(globs, "**/*."+strings.TrimPrefix(ext, "."))
	}
	watchers := make([]protocol.FileSystemWatcher, len(globs))
	for i, glob := range globs {
		watchers[i] = protocol.FileSystemWatcher{
			GlobPattern: protocol.Pattern(glob),
			Kind:        protocol.WatchKindCreate | protocol.WatchKindChange | protocol.WatchKindDelete,
		}
	}
	opts := protocol.DidChangeWatchedFilesRegistrationOptions{Watchers: watchers}
	optsJSON, err := protocol.Marshal(opts)
	if err != nil {
		s.logger.Printf("server: marshal watched-files registration options: %v", err)
		return
	}
	params := &protocol.RegistrationParams{
		Registrations: []protocol.Registration{{
			ID:              watchedFilesRegistrationID,
			Method:          protocol.MethodWorkspaceDidChangeWatchedFiles,
			RegisterOptions: protocol.LSPAny(optsJSON),
		}},
	}
	if _, err := s.rpc.Request(ctx, protocol.MethodClientRegisterCapability, params); err != nil {
		s.logger.Printf("server: register workspace/didChangeWatchedFiles: %v", err)
		return
	}
	s.files.Watch()
}

// rootFromInitializeParams resolves the workspace root directory from an
// initialize request: the directory covering the client's workspace folders
// if it sent any (see workspaceRoot), otherwise the deprecated rootUri, read
// directly from the raw params rather than through
// protocol.InitializeParams.RootURI (deprecated in favour of
// workspaceFolders) — the LSP spec still requires servers to fall back to it
// for clients that predate workspaceFolders, so it cannot simply be dropped.
func rootFromInitializeParams(p *protocol.InitializeParams, params json.RawMessage) (string, error) {
	if folders := workspaceFolderPaths(p); len(folders) > 0 {
		return workspaceRoot(folders), nil
	}
	var legacy struct {
		RootURI *uri.URI `json:"rootUri"`
	}
	if err := json.Unmarshal(params, &legacy); err == nil && legacy.RootURI != nil {
		return legacy.RootURI.FsPath(), nil
	}
	return "", fmt.Errorf("server: initialize: no rootUri or workspaceFolders in params")
}
