// Package server wires golance's independent internal packages (rpc,
// overlay, graph, check, langfeat, xref, index, store) into a running LSP
// server: handler registration, coordinate conversion between the LSP wire
// protocol and each package's own coordinate system, and process lifecycle
// (workspace load, indexer subprocess, incremental reindex).
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.lsp.dev/protocol"

	golance "github.com/sivchari/golance"
	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/depindex"
	"github.com/sivchari/golance/internal/filestat"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/rename"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// Version is golance's user-visible version string, reported in
// InitializeResult.ServerInfo and by cmd/golance's -version flag. The
// canonical value lives in the repo-root version.go, which tagpr bumps on
// release.
const Version = golance.Version

// Options configures a Server.
type Options struct {
	// Logger receives diagnostic log lines. Defaults to log.Default().
	Logger *log.Logger
	// IndexJobs bounds index build parallelism (index.Options.Parallelism)
	// in the indexer subprocess. 0 uses index's own default.
	IndexJobs int
	// MemLimit is forwarded to the indexer subprocess as GOMEMLIMIT. Empty
	// leaves the Go runtime's default memory limit in place.
	MemLimit string
	// Offline forbids the initial graph load and the indexer subprocess
	// from downloading modules (GOPROXY=off).
	Offline bool
	// SessionIdleTimeout is how long a module's session outlives its last
	// open file. 0 uses defaultSessionIdleTimeout, negative keeps it loaded.
	SessionIdleTimeout time.Duration
	// WatchDebounce is how long handleDidChangeWatchedFiles waits for .go
	// file-change notifications to go quiet before revalidating the
	// workspace (see watchDebouncer). <= 0 uses defaultWatchDebounce.
	WatchDebounce time.Duration
	// ClientGone is called at most once, from a background goroutine, when
	// the client process from initialize's processId no longer exists (see
	// watchClientProcess). nil disables the check entirely.
	ClientGone func()
}

// workspace bundles every value that depends on the current import graph
// snapshot, so a workspace/didChangeWatchedFiles-triggered reload can swap
// them in atomically without a lock on the read path.
type workspace struct {
	root string
	snap *graph.Snapshot
	// graphSrc is the check.SnapshotSource ws.engine resolves
	// PackageForFile against. It is retargeted in place (check.GraphSource
	// .Retarget), rather than replaced, across every setWorkspace call that
	// reuses engine — see setWorkspace's own doc for when that is and why
	// it is sound.
	graphSrc *check.GraphSource
	engine   *check.Engine
	// rootFallback is a second, small check.Engine dedicated to resolving a
	// root-package import engineImporter's decodeRoot tier could not answer
	// (no facts-index data yet, or a stale blob) — never
	// engine itself, whose own cache exists to serve this session's actually
	// open files. See setWorkspace's own construction of it for why sharing
	// engine's cache with root-import resolution risked growing it to
	// workspace scale. Reused or rebuilt in lockstep with engine across a
	// setWorkspace call — see setWorkspace's reuse branch.
	rootFallback *check.Engine
	// imports returns the importer engine resolves a check's imports with,
	// which a rename resolves the packages it does not check with too.
	imports  check.Importer
	depCache *depCacheHolder
	// depProvider resolves non-workspace (standard library, module
	// dependency, test-only) packages by type-checking their own real
	// source on demand (internal/depcheck), for navigation consumers that
	// need an exact declaration position or unexported visibility into a
	// dependency — currently only langfeat.DependencyDefinition (see
	// dependencyDefinition in handlers_xref.go). Unlike depCache, this
	// Provider is a server-lifetime value setWorkspace installs by pointer
	// (see (*Server).ensureDepProvider): it is only rebuilt from scratch
	// when the workspace's dependency set has actually changed, and simply
	// retargeted at the new snapshot otherwise, so its type-check cache
	// survives an ordinary workspace edit's setWorkspace call instead of
	// being discarded and rebuilt cold every time (see ensureDepProvider's
	// own doc for the production stall this fixes).
	depProvider *depcheck.Provider
	fileToPkg   map[string]string
	// dirToPkg maps a package's directory to its import path, the fallback
	// pkgPathForFile uses for a file fileToPkg does not itself know about —
	// in particular an in-package _test.go file, which graph.Package.GoFiles
	// never includes (see internal/graph's loadMode). Mirrors
	// internal/check.GraphSource.PackageForFile's identical fallback, built
	// from the same snap.Packages.
	dirToPkg map[string]string
	// pkgNameIndex maps a graph-known package's declared name (e.g.
	// "strings") to the sorted import paths of every package sharing that
	// name — the candidate source for unimported-package completion (see
	// unimportedPackageCandidates/unimportedMemberCandidates). Built once
	// per snapshot from snap.Packages' already-loaded Name field (free —
	// see graph.Package.Name's doc), never touched again until the next
	// setWorkspace, so a completion request never walks the graph itself.
	pkgNameIndex map[string][]string
}

// indexState bundles the per-root index database, the CAS its facts and
// export data live in, and the Resolver over both. It is nil until the
// indexer subprocess completes a build successfully.
type indexState struct {
	db       *store.DB
	cas      *store.CAS
	resolver *xref.Resolver
	// seeded records whether this index was installed via
	// trySeedFromSibling (cloned from a sibling checkout's own database)
	// rather than an ordinary warm open or indexer build: revalidateIndex's
	// chooseIndexRevalidateAction uses this to apply
	// indexSeededRepairThreshold's higher ceiling instead of
	// indexRepairThreshold's ordinary one, since a freshly seeded index's
	// staleness is a branch diff, not everyday same-branch drift.
	seeded bool
}

// Server wires golance's independent internal packages into a running LSP
// server. Construct with New, which registers every handler on rpcServer;
// call rpcServer.Serve to run it.
type Server struct {
	// renames carries a prepareRename's work over to the rename following it.
	renames rename.Cache

	opts    Options
	logger  *log.Logger
	rpc     *rpc.Server
	overlay *overlay.Overlay
	// unsaved tracks the open files whose declarations the facts index does
	// not hold, see unsavedAPI.
	unsaved *unsavedAPI

	// set is the connection's sessions (see sessions.go), nil in a Server
	// not built by New, which is then the only one.
	set *sessionSet
	// key, ctx, cancel, bg and released describe a session other than the
	// primary, whose ctx is nil.
	key      sessionKey
	ctx      context.Context
	cancel   context.CancelFunc
	bg       sync.WaitGroup
	bgMu     sync.Mutex // guards released, and bg's Add against release
	released bool
	// idleTimer releases an unused session; guarded by set.mu.
	idleTimer *time.Timer

	// setWorkspaceMu serializes setWorkspace end to end: two concurrent
	// calls (e.g. two overlapping handleDidChangeWatchedFiles-triggered
	// revalidateGraph goroutines) must not both take the reuse branch and
	// interleave their graphSrc.Retarget/depCache.invalidate/s.ws.Store
	// calls, which could publish a workspace whose installed snap disagrees
	// with what the shared graphSrc/depCache were last mutated to reflect.
	setWorkspaceMu sync.Mutex

	ws    atomic.Pointer[workspace]
	idx   atomic.Pointer[indexState]
	hints atomic.Pointer[map[langfeat.HintKind]bool] // enabled inlay hint kinds; nil until "initialize" or workspace/didChangeConfiguration sets it, meaning every kind enabled (see hintsEnabled)

	// config is the client's configuration (see configuration.go).
	config configState
	// watchConfigReg is true if the client accepts a dynamic
	// workspace/didChangeConfiguration registration.
	watchConfigReg atomic.Bool

	// loadMu serializes import graph loads (see reloadGraph).
	loadMu sync.Mutex
	// configSwitching is true while installSnapshot waits to replace the
	// workspace with one of a different configuration.
	configSwitching atomic.Bool
	// buildCancelMu guards buildCancel, which cancels the running index
	// build.
	buildCancelMu sync.Mutex
	buildCancel   context.CancelFunc

	// codeLenses holds the enabled code lens sources; nil until
	// "initialize" or workspace/didChangeConfiguration sets it, meaning
	// golance's own defaults apply (see codeLensesEnabled/defaultCodeLenses
	// in handlers_codelens.go — the same nil-means-default convention as
	// hints above).
	codeLenses atomic.Pointer[map[codeLensSource]bool]

	completionClient atomic.Pointer[completionClient] // nil until "initialize"
	completionPrefs  atomic.Pointer[completionPreferences]
	completions      completionCache

	// depProviderMu guards depProviderKey/depProviderSrc/depProviderVal/
	// depExportProviderVal/depExportsVal — the server-lifetime depcheck.
	// Provider(s) and depexport.Cache pair setWorkspace installs into each
	// new workspace's own depProvider field (see ensureDepProvider). Kept
	// here, not per-workspace, precisely so they can OUTLIVE a workspace:
	// their whole reason to exist is surviving a setWorkspace swap that
	// leaves the dependency set (see depsKey) unchanged.
	depProviderMu  sync.Mutex
	depProviderKey string
	depProviderSrc *depMetadataSource
	depProviderVal *depcheck.Provider
	// depExportProviderVal is a SEPARATE depcheck.Provider dedicated to
	// depExportsVal's own checks — never given SetExportSource, unlike
	// depProviderVal. See ensureDepProvider's doc for why export-data
	// production must never resolve a transitive import via the decode fast
	// path depProviderVal itself uses for navigation: doing so writes an
	// export-data blob gcexportdata.Write accepts but a later
	// gcexportdata.Read of the same bytes cannot reliably decode.
	depExportProviderVal *depcheck.Provider
	// depExportsVal is checked via depExportProviderVal (rebuilt alongside
	// it, never independently — see ensureDepProvider), backed by
	// depExportCAS below for cross-session persistence.
	depExportsVal *depexport.Cache
	// depMethodSetsVal indexes the method sets of the same dependency set,
	// for implementation queries; built on the first one.
	depMethodSetsVal *depindex.Lazy
	// warmOpen holds queries while an existing index is being opened.
	warmOpen warmOpenGate
	// indexBuild holds the answers that cannot be given without the index,
	// from the load of the workspace until there is one or none is coming.
	indexBuild warmOpenGate
	// buildingCold is set once there turns out to be no index to open, so that
	// open files are answered from their own closures while one is built. A
	// warm open that is merely slow does not set it.
	buildingCold atomic.Bool
	// indexLag holds the cross-reference queries while the index is behind
	// the workspace, repairWait at most unless they fail for it.
	indexLag   indexLag
	repairWait time.Duration
	// depExportCAS is the machine-global, content-addressed store
	// internal/depexport persists checked non-root dependency export data
	// into (see its own package doc): unlike depProviderVal, this is opened
	// ONCE for this Server's entire lifetime in New, never rebuilt by
	// ensureDepProvider — a dependency's checked export data is repository-
	// independent, so this is shared across every workspace this session
	// (or any other golance session on this machine) ever opens. nil if it
	// could not be opened (logged in New); depexport.Cache tolerates a nil
	// CAS by resolving every dependency correctly without ever persisting
	// or reusing the result (see its own doc).
	depExportCAS *store.CAS

	// decls keeps declarations of other packages read for hovers and
	// signature help.
	decls declCache

	// answers keeps what was computed for the open documents.
	answers answerCache

	// idxMu serializes every revalidateIndex/buildIndex invocation: without
	// it, the once-per-session post-initialize background check
	// (lifecycle.go) and a watched-files-triggered revalidateWorkspace pass
	// (workspace.go) can both observe s.idx as "stale, not yet nil'd" and
	// race on closing/rebuilding it concurrently — a nil-pointer panic in
	// the interleaving where one goroutine's Store(nil) lands between the
	// other's own Load and Close, redundant indexer subprocesses otherwise,
	// and no guarantee the slower rebuild doesn't overwrite a fresher one's
	// result. Holding it across an entire rebuild (including the indexer
	// subprocess's exit) also means at most one indexer subprocess ever
	// runs at a time.
	idxMu sync.Mutex

	// reindexWG counts detached reindex attempts currently registered
	// against the database s.idx.Load() pointed at when they registered
	// (see documentsync.go's beginReindex/reindexIfStillCurrent).
	// revalidateIndex's rebuild branch (indexer.go) waits on this — while
	// still holding idxMu, so no new registration can race the wait itself,
	// since beginReindex also requires idxMu — before closing the database
	// it is about to replace, so a detached reindex's write against it is
	// always either fully registered-and-completed before that Close, or
	// never registered (and so never attempted) at all.
	reindexWG sync.WaitGroup

	// pending is the packages changed since the index read them.
	pending pendingPackages

	// warmCompare is set from installing an index opened from disk until it
	// is first compared with the files, see recheckAfterWarmComparison.
	warmCompare atomic.Bool

	// analyzers runs go/analysis analyzers over checked packages.
	analyzers *analyzerScheduler

	// newerGo warns when the workspace's Go outruns this binary's.
	newerGo *goVersionNotice

	// files answers requests' stats of package files, shared by every
	// session of a client. Nil passes them through.
	files *filestat.Cache
	// moduleVersions tells checked packages their module's Go version.
	moduleVersions analysis.ModuleVersions

	// imports explains failed imports and looks up new ones.
	imports *importResolver

	diagMu sync.Mutex
	// diagFiles is keyed by check.Result.PkgPath, not directory: a directory
	// can hold two independent units (its base package and, separately, its
	// external "_test" package — see internal/check's unitKey), each
	// publishing its own Result, so tracking per-directory would let one
	// unit's publish clear the other's not-yet-republished diagnostics (see
	// publishDiagnostics's doc).
	diagFiles map[string]map[string]bool // check.Result.PkgPath -> files last published with diagnostics
	// syntaxOnly is the files among them published by a partial result.
	syntaxOnly map[string]bool
	// indexDiags publishes for the files diagFiles does not cover.
	indexDiags indexDiagnostics
	// closedRecheck checks for indexDiags what unsaved edits affect.
	closedRecheck closedRecheck

	indexBuildingWarned atomic.Bool // one-time window/logMessage while the index is still building
	indexFailedWarned   atomic.Bool // one-time window/showMessage after an indexer failure
	// indexGivenUp is set while there is no index and none is being built.
	indexGivenUp atomic.Bool

	watch           *watchDebouncer                     // coalesces workspace/didChangeWatchedFiles .go events into revalidateWorkspace passes
	watchFP         *watchFingerprints                  // recognizes and suppresses a no-op watched-files event before it reaches s.watch (see watchFingerprints)
	contentFormat   atomic.Pointer[protocol.MarkupKind] // what the client asks for hovers in (see clientContentFormat)
	hoverSettings   atomic.Pointer[hoverOptions]
	watchDynamicReg atomic.Bool // client declared workspace.didChangeWatchedFiles.dynamicRegistration support at initialize (see handleInitialized)

	inlayHintRefreshSupport      atomic.Bool // client declared workspace.inlayHint.refreshSupport at initialize (see refreshInlayHints)
	semanticTokensRefreshSupport atomic.Bool // client declared workspace.semanticTokens.refreshSupport at initialize (see refreshSemanticTokens)
	codeLensRefreshSupport       atomic.Bool // client declared workspace.codeLens.refreshSupport at initialize (see refreshCodeLens)

	calleeWait   time.Duration                    // how long listing code actions waits for another package
	browse       browseFiles                      // documents written for the editor to show, removed by Stop
	actionClient atomic.Pointer[codeActionClient] // what the client takes back from a code action, set at initialize
	// flatSymbols is set at initialize if the client takes no hierarchy of
	// document symbols.
	flatSymbols atomic.Bool
	// foldLinesOnly is set at initialize, before any answer is kept, if the
	// client folds whole lines only.
	foldLinesOnly atomic.Bool
	// tokenFilter is what the client reads of semantic tokens, set likewise.
	tokenFilter atomic.Pointer[langfeat.TokenFilter]
	// planRefactorings and loadPackage are where listing code actions spends
	// its time. They are fields so that tests can see when that happens.
	planRefactorings func(*langfeat.ActionQuery) ([]langfeat.Refactoring, error)
	loadPackage      func(context.Context, *workspace, string) (*check.CheckedPackage, error)

	// clientInitialized reports whether the client's "initialized"
	// notification has been received (set by handleInitialized). The LSP
	// spec forbids any server-initiated request before that point.
	// setWorkspace's own workspace-ready refresh (see
	// workspaceReadyRefreshes) needs this explicit check because its very
	// first call happens synchronously inside handleInitialize — well
	// before the client can have sent "initialized" — unlike
	// registerWatchedFiles, which is safe by construction simply because
	// handleInitialized is its only caller.
	clientInitialized atomic.Bool

	// sessionID uniquely identifies this Server instance (not just this
	// process — see newSessionID's doc), embedded in this session's own
	// private index database filename (see privateIndexDBFile) once
	// usePrivateIndex is set.
	sessionID string

	// usePrivateIndex reports whether this session has switched from the
	// shared per-root facts index (indexDBFile) to a session-private one
	// (privateIndexDBFile) after finding the shared database locked by
	// another live session (see switchToPrivateIndex). Sticky for the rest
	// of the session once set: dbPath, and the file Stop removes, must
	// keep agreeing on the same path.
	usePrivateIndex atomic.Bool

	// dirtyMu guards dirtyPkgs.
	dirtyMu sync.Mutex
	// dirtyPkgs records package import paths handleDidSave saved while
	// s.idx was nil (index still building, or briefly swapped out mid
	// revalidateIndex), pending reindex once an index becomes available —
	// see markDirty/takeDirty/drainDirty. Without this, such a save was
	// simply lost until some unrelated later change happened to touch the
	// same package again.
	dirtyPkgs map[string]bool

	// wsReady is closed exactly once, by whichever comes first: the first
	// setWorkspace call to install a workspace, or failWorkspaceLoad
	// recording that the initial load failed (see waitWorkspace) —
	// signaling any blocked caller that it should re-read s.workspace(),
	// which is non-nil after an install and nil after a failure. Relevant
	// only during the async window between handleInitialize returning and
	// its background loadWorkspaceAsync call finishing; an already-ready
	// session never observes it closed, since waitWorkspace checks
	// s.workspace() itself first.
	wsReady     chan struct{}
	wsReadyOnce sync.Once

	// modules holds the diagnostics the check engine does not produce.
	modules moduleState
	// templates caches the workspace's template files.
	templates templateState
	// templateExts is the templateExtensions setting, kept on the primary.
	templateExts atomic.Pointer[[]string]

	// wsLoadErr records why the initial workspace load failed (e.g. an untidy
	// go.mod: `go: updates to go.mod needed`) while s.workspace() is still
	// nil, or nil when no failure is outstanding. Set by failWorkspaceLoad,
	// cleared by setWorkspace once any load finally succeeds. Read by
	// indexUnavailableError so a request reports the real cause instead of a
	// misleading "index still building", and by handleDidChangeWatchedFiles
	// to know a go.mod/go.sum/go.work change should retry the load.
	wsLoadErr atomic.Pointer[workspaceLoadError]
	// wsLoadRetrying is true while a go.mod-triggered retry of the failed
	// initial load is in flight, so a burst of watched-file events (an editor
	// saving go.mod and go.sum together) starts one retry, not several
	// racing loadWorkspaceAsync runs against the same index database.
	wsLoadRetrying atomic.Bool
	// untidyWarned is true once the user has been told go.mod is untidy and
	// no tidy graph load has happened since, so repeated reloads of the same
	// untidy module (every revalidateGraph pass) warn once, not each time.
	// See warnIfUntidyGoMod.
	untidyWarned atomic.Bool

	// pendingOpensMu guards pendingOpens.
	pendingOpensMu sync.Mutex
	// pendingOpens records document paths handleDidOpen saw while
	// s.workspace() was still nil (the async window right after
	// handleInitialize, before loadWorkspaceAsync's first setWorkspace call
	// completes), pending SetFocus/Invalidate once a workspace becomes
	// available — see markPendingOpen/takePendingOpens/drainPendingOpens.
	// Without this, a client's didOpen sent immediately after "initialized"
	// — a normal sequence, and now a much wider window than before this
	// window's load moved off the "initialize" response's own critical
	// path — would never have its buffer focused (exempted from the check
	// engine's LRU eviction) or its first diagnostics recheck scheduled,
	// until some unrelated later edit happened to touch the same package.
	// Mirrors dirtyPkgs' identical queue-until-available pattern for a
	// didSave landing while s.idx is nil.
	pendingOpens map[string]bool
}

// New constructs a Server and registers its LSP handlers on rpcServer.
// Handlers reject cross-reference and interactive requests gracefully
// until the "initialize" request populates the workspace.
func New(rpcServer *rpc.Server, opts Options) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	s := &Server{
		opts:      opts,
		logger:    logger,
		rpc:       rpcServer,
		overlay:   overlay.New(),
		diagFiles: make(map[string]map[string]bool),
		sessionID: newSessionID(),
		wsReady:   make(chan struct{}),
		config:    configState{ready: make(chan struct{})},

		calleeWait: defaultCalleeWait,
		repairWait: repairWaitLimit,

		planRefactorings: langfeat.Refactorings,
		loadPackage:      enginePackage,
	}
	s.set = newSessionSet(s)
	s.unsaved = newUnsavedAPI(s.overlay)
	s.files = s.newFileCache()
	s.moduleVersions.Stat = s.files.Stat
	// depExportCAS is opened once, here, for this Server's entire lifetime
	// (see its own doc): best-effort, since a failure here must not stop
	// the server from starting — dependency navigation and checking still
	// work correctly without it, just without persisting across sessions
	// (see internal/depexport.Cache's nil-CAS handling).
	if cas, err := store.OpenCAS(depExportCASDir()); err != nil {
		logger.Printf("golance: open dependency export cache: %v; dependency navigation and checking will not persist across sessions", err)
	} else {
		s.depExportCAS = cas
	}
	s.watch = newWatchDebouncer(opts.WatchDebounce, s.revalidateWorkspace)
	s.watchFP = newWatchFingerprints()
	s.wire()
	s.analyzers = newAnalyzerScheduler(s)
	s.newerGo = newGoVersionNotice()
	s.imports = newImportResolver(s)
	return s
}

// wire registers every LSP method this Server answers on s.rpc. Definition,
// references, implementation, workspace/symbol, and rename run on the
// Background pool (see internal/rpc.Priority) since they are workspace-wide
// queries; every other request is Interactive.
func (s *Server) wire() {
	s.rpc.Handle(protocol.MethodInitialize, rpc.Interactive, s.handleInitialize)
	s.rpc.Handle(protocol.MethodShutdown, rpc.Interactive, s.handleShutdown)

	s.rpc.HandleNotification(protocol.MethodInitialized, s.handleInitialized)
	s.rpc.HandleNotification(protocol.MethodTextDocumentDidOpen, s.handleRoutedDidOpen)
	s.rpc.HandleNotification(protocol.MethodTextDocumentDidChange, s.routedDocument((*Server).handleDidChange))
	s.rpc.HandleNotification(protocol.MethodTextDocumentDidSave, s.routedDocument((*Server).handleDidSave))
	s.rpc.HandleNotification(protocol.MethodTextDocumentDidClose, s.handleRoutedDidClose)
	s.rpc.HandleNotification(protocol.MethodWorkspaceDidChangeWatchedFiles, s.handleSessionsWatchedFiles)
	s.rpc.HandleNotification(protocol.MethodWorkspaceDidChangeConfiguration, s.handleDidChangeConfiguration)
	s.rpc.HandleNotification(protocol.MethodWorkspaceDidChangeWorkspaceFolders, s.handleDidChangeWorkspaceFolders)

	// What says a file may have changed is heeded as it arrives: a request
	// for another document does not wait for the notification's handler.
	for _, method := range []string{
		protocol.MethodTextDocumentDidOpen,
		protocol.MethodTextDocumentDidSave,
		protocol.MethodTextDocumentDidClose,
		protocol.MethodWorkspaceDidChangeWatchedFiles,
		protocol.MethodWorkspaceDidChangeWorkspaceFolders,
	} {
		s.rpc.OnArrival(method, func() { s.files.Forget() })
	}

	s.rpc.Handle(protocol.MethodTextDocumentHover, rpc.Interactive, s.instrument(protocol.MethodTextDocumentHover, s.forDocument(protocol.MethodTextDocumentHover, (*Server).handleHover)))
	s.rpc.Handle(protocol.MethodTextDocumentSignatureHelp, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentSignatureHelp, (*Server).handleSignatureHelp))
	s.rpc.Handle(protocol.MethodTextDocumentDocumentSymbol, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentDocumentSymbol, (*Server).handleDocumentSymbol))
	s.rpc.Handle(protocol.MethodTextDocumentInlayHint, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentInlayHint, (*Server).handleInlayHint))
	s.rpc.Handle(protocol.MethodTextDocumentFormatting, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentFormatting, (*Server).handleFormatting))
	s.registerCodeActionHandlers()
	s.registerSemanticHandlers()

	s.rpc.Handle(protocol.MethodTextDocumentDefinition, rpc.Background, s.instrument(protocol.MethodTextDocumentDefinition, s.forDocument(protocol.MethodTextDocumentDefinition, (*Server).handleDefinition)))
	s.rpc.Handle(protocol.MethodTextDocumentReferences, rpc.Background, s.instrument(protocol.MethodTextDocumentReferences, s.forDocument(protocol.MethodTextDocumentReferences, (*Server).handleReferences)))
	s.rpc.Handle(protocol.MethodTextDocumentImplementation, rpc.Background, s.instrument(protocol.MethodTextDocumentImplementation, s.forDocument(protocol.MethodTextDocumentImplementation, (*Server).handleImplementation)))
	s.rpc.Handle(protocol.MethodWorkspaceSymbol, rpc.Background, s.handleWorkspaceSymbol)
	s.rpc.Handle(protocol.MethodTextDocumentRename, rpc.Background, s.forDocument(protocol.MethodTextDocumentRename, (*Server).handleRename))
	s.registerNavHandlers()

	// prepareCallHierarchy/outgoingCalls type-check a single package (the
	// same checkedFile machinery hover/completion use), so they run
	// Interactive like those; incomingCalls instead answers from the
	// persisted reverse reference index (like references), so it runs
	// Background alongside it. See handlers_callhierarchy.go's doc.
	s.rpc.Handle(protocol.MethodTextDocumentPrepareCallHierarchy, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentPrepareCallHierarchy, (*Server).handlePrepareCallHierarchy))
	s.rpc.Handle(protocol.MethodCallHierarchyIncomingCalls, rpc.Background, s.routed((*Server).handleIncomingCalls))
	s.rpc.Handle(protocol.MethodCallHierarchyOutgoingCalls, rpc.Interactive, s.routed((*Server).handleOutgoingCalls))

	// prepareTypeHierarchy type-checks a single package like
	// prepareCallHierarchy, so it runs Interactive; supertypes/subtypes
	// answer from the persisted facts index (like implementation), so they
	// run Background alongside it. See handlers_typehierarchy.go's doc.
	s.rpc.Handle(protocol.MethodTextDocumentPrepareTypeHierarchy, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentPrepareTypeHierarchy, (*Server).handlePrepareTypeHierarchy))
	s.rpc.Handle(protocol.MethodTypeHierarchySupertypes, rpc.Background, s.routed((*Server).handleTypeHierarchySupertypes))
	s.rpc.Handle(protocol.MethodTypeHierarchySubtypes, rpc.Background, s.routed((*Server).handleTypeHierarchySubtypes))

	// textDocument/codeLens type-checks a single package like
	// prepareCallHierarchy/handleDocumentSymbol, needs no facts index, and
	// is per-file and lightweight, so it runs Interactive alongside them.
	// workspace/executeCommand runs the commands those lenses emit; each
	// request already gets its own goroutine (see internal/rpc.pool), so a
	// slow `go test` invocation cannot block any other Interactive or
	// Background request. See handlers_codelens.go's doc.
	s.rpc.Handle(protocol.MethodTextDocumentCodeLens, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentCodeLens, (*Server).handleCodeLens))
	s.rpc.Handle(protocol.MethodWorkspaceExecuteCommand, rpc.Interactive, s.routed((*Server).handleExecuteCommand))
}

// instrument wraps h so that, after it returns, a total duration at or past
// slowRequestThreshold is logged at INFO: method, duration, and — for a
// handler whose own call chain threads the request's phaseTimer through
// (see withPhaseTimer/phaseTimerFrom; currently handleDefinition,
// handleImplementation, handleReferences, and every resolveCheckedPackage
// caller, i.e. hover and the definition/type-definition fallback paths) —
// the single phase that took longest, e.g. "engine.Get" versus
// "depcheck.check" versus "facts". This exists so a field report of an
// intermittently slow navigation query ("worked fast at first, then
// stalled") can be diagnosed straight from a user's server log, without
// asking them to reproduce it under a profiler. handleReferences also
// installs pt as an internal/xref.StatsSink (see its own doc), so a slow
// References query's line additionally reports how many closure-walk units
// it visited and how many bytes/records that cost (see
// phaseTimer.countsSuffix) — "" for every other handler, unaffected. A
// request that finishes under the threshold costs one time.Since call and
// nothing else — no allocation, no log line.
func (s *Server) instrument(method string, h rpc.RequestHandler) rpc.RequestHandler {
	return func(ctx context.Context, params json.RawMessage) (any, error) {
		ctx, pt := withPhaseTimer(ctx)
		start := time.Now()
		result, err := h(ctx, params)
		if d := time.Since(start); d >= slowRequestThreshold {
			counts := pt.countsSuffix()
			if phase, phaseDur := pt.dominant(); phase != "" {
				s.logger.Printf("golance: slow request: method=%s duration=%s dominant_phase=%s dominant_phase_duration=%s%s", method, d, phase, phaseDur, counts)
			} else {
				s.logger.Printf("golance: slow request: method=%s duration=%s%s", method, d, counts)
			}
		}
		return result, err
	}
}

// Stop releases session resources that outlive rpcServer.Serve itself:
// s.watch's own pending/in-flight debounce work (see watchDebouncer.Stop),
// and — if this session ever fell back to one (see switchToPrivateIndex) —
// this session's own private facts index database, closed and removed so
// it does not outlive the session (see closePrivateIndex). Background work
// launched via s.rpc.Go (the indexer subprocess, a didSave-triggered
// reindex) already stops on its own once Serve cancels its context, and is
// drained by Serve's own wg.Wait before Serve returns, so by the time Stop
// runs nothing is still reading s.idx concurrently. Callers should call
// this after Serve returns.
func (s *Server) Stop() {
	if s.set != nil {
		s.set.shutdownAll()
	}
	s.closeDocumentsAndAnalyzers()
	s.watch.Stop()
	s.stopModuleDiagnostics()
	s.closePrivateIndex()
}

// closeDocumentsAndAnalyzers removes the documents written for the editor and
// ends s's analyses and its recheck of closed files.
func (s *Server) closeDocumentsAndAnalyzers() {
	if err := s.browse.close(); err != nil {
		s.logger.Printf("server: remove the document directory: %v", err)
	}
	s.stopClosedRecheck()
	s.analyzers.close()
	s.imports.close()
}

// workspace returns the current workspace bundle, or nil before the
// "initialize" request has completed.
func (s *Server) workspace() *workspace { return s.ws.Load() }

// workspaceLoadError is a failed initial workspace load: the root it was
// attempted for (so a retry targets the same root) and its cause.
type workspaceLoadError struct {
	root string
	err  error
}

// releaseWorkspaceWaiters lets every current and future waitWorkspace caller
// go, with whatever workspace there is.
func (s *Server) releaseWorkspaceWaiters() {
	// nil for a Server built as a literal rather than by New.
	if s.wsReady != nil {
		s.wsReadyOnce.Do(func() { close(s.wsReady) })
	}
}

// failWorkspaceLoad records that loading root's import graph failed with err,
// releases every current and future waitWorkspace caller (which then sees a
// nil workspace right away instead of waiting out its request timeout),
// and tells the user, since the log alone never reaches the editor. The
// message names the recovery step because handleDidChangeWatchedFiles retries
// the load on the next go.mod/go.sum/go.work change.
//
// Safe to call again after a failed retry: wsReadyOnce makes the release a
// no-op the second time, and the user gets a fresh message for the new
// failure.
func (s *Server) failWorkspaceLoad(root string, err error) {
	s.wsLoadErr.Store(&workspaceLoadError{root: root, err: err})
	s.releaseWorkspaceWaiters()
	what := "workspace packages"
	if s.key.root != "" {
		what = "module " + s.key.root
	}
	s.showMessage(protocol.MessageTypeError, fmt.Sprintf("golance: failed to load %s: %v; fix it (e.g. run `go mod tidy`) and save go.mod to retry", what, err))
}

// waitWorkspace returns the current workspace, blocking until one becomes
// available, the initial load fails (see failWorkspaceLoad), or ctx is done,
// whichever comes first, if none is loaded yet; the last two return nil.
// checkedFile — the resolution chokepoint behind hover, completion,
// signature help, and textDocument/definition's index-unavailable fallback
// — uses this instead of workspace() so a request arriving during
// golance's async initial graph load (see handleInitialize/
// loadWorkspaceAsync) gets a real answer once that finishes, within
// whatever the client's own ctx allows (its request timeout, or an
// explicit $/cancelRequest), rather than an immediate empty result for the
// window's whole duration — mirroring how gopls itself generally waits for
// its own snapshot to become ready rather than answering empty. A request
// waiting here occupies no worker.
func (s *Server) waitWorkspace(ctx context.Context) *workspace {
	ws := s.workspace()
	if ws != nil {
		return ws
	}
	rpc.Await(ctx, func() {
		select {
		case <-s.wsReady:
			ws = s.workspace()
		case <-ctx.Done():
		}
	})
	return ws
}

// markPendingOpen records path as seen by handleDidOpen while s.workspace()
// was still nil, pending SetFocus/Invalidate once one becomes available
// (see drainPendingOpens).
func (s *Server) markPendingOpen(path string) {
	s.pendingOpensMu.Lock()
	defer s.pendingOpensMu.Unlock()
	if s.pendingOpens == nil {
		s.pendingOpens = make(map[string]bool)
	}
	s.pendingOpens[path] = true
}

// takePendingOpens returns every document path markPendingOpen recorded
// since the last takePendingOpens call, clearing the set.
func (s *Server) takePendingOpens() []string {
	s.pendingOpensMu.Lock()
	defer s.pendingOpensMu.Unlock()
	if len(s.pendingOpens) == 0 {
		return nil
	}
	paths := make([]string, 0, len(s.pendingOpens))
	for p := range s.pendingOpens {
		paths = append(paths, p)
	}
	s.pendingOpens = nil
	return paths
}

// drainPendingOpens applies SetFocus/Invalidate — the same bookkeeping
// handleDidOpen itself performs when the workspace is already ready — to
// every document path markPendingOpen recorded while it was not, against
// the just-installed ws. Called unconditionally from setWorkspace: a no-op
// once the pending set has already been drained once (the ordinary case
// for every setWorkspace call after the workspace's first ever install).
func (s *Server) drainPendingOpens(ws *workspace) {
	for _, path := range s.takePendingOpens() {
		s.focusAndCheck(ws, path)
	}
}

// nonWorkspacePackageForFile returns the real import path of the
// graph-known, non-workspace package (GOROOT or a module-cache dependency —
// see internal/depcheck's package doc) containing path, if any. A workspace
// package — one that matched a Load pattern directly (graph.Package.Root) —
// or a workspace directory's own external "_test" package (isExternalTestOfRoot)
// always returns ok=false here, even though fileToPkg/dirToPkg know it too:
// a workspace file (of either kind) keeps using ws.engine's own compilation
// pipeline (internal/typecheck's export-data importer for ITS dependencies
// remains the right tool for compilation input, per internal/depcheck's
// package doc); only a genuine dependency file routes to ws.depProvider
// (see resolveCheckedPackage). Mirrors internal/check.GraphSource.PackageForFile's
// file-then-directory fallback, over the same fileToPkg/dirToPkg maps.
func (ws *workspace) nonWorkspacePackageForFile(path string) (pkgPath string, ok bool) {
	pp, hit := ws.fileToPkg[path]
	if !hit {
		pp, hit = ws.dirToPkg[filepath.Dir(path)]
	}
	if !hit {
		return "", false
	}
	pkg, ok := ws.snap.Package(pp)
	if !ok || pkg.Root || isExternalTestOfRoot(ws.snap, pkg) {
		return "", false
	}
	return pp, true
}

// pkgPathForFile returns the import path of the package containing path, if
// path is part of the loaded workspace. An external "_test" package's own
// file (isExternalTestOfRoot) resolves directly via ws.fileToPkg, to its own
// distinct pkgPath rather than the base package's. If path is not itself a
// known Go file at all (e.g. an in-package _test.go file, which
// ws.fileToPkg never includes — see internal/graph's loadMode), it falls
// back to matching path's directory against a known package's directory,
// exactly as internal/check.GraphSource.PackageForFile does for the same
// case.
func (s *Server) pkgPathForFile(path string) (string, bool) {
	ws := s.workspace()
	if ws == nil {
		return "", false
	}
	if p, ok := ws.fileToPkg[path]; ok {
		return p, true
	}
	p, ok := ws.dirToPkg[filepath.Dir(path)]
	return p, ok
}
