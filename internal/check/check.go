// Package check is an on-demand type checking engine: it type-checks the
// single Go package a file belongs to, resolving that package's
// dependencies from export data rather than re-checking them (see
// internal/typecheck). Results are cached per package directory, kept fresh
// against overlay/disk content via a content hash. Background rechecks
// (Invalidate) start at once and supersede one another, at most one per
// package at a time; request-driven checks (Get) are deduplicated and run
// detached from any one requester, on the engine's own lifecycle ctx, so
// they run to completion and warm the cache whether or not a caller is still
// waiting on them, until an edit replaces the content they check — see Get's
// doc. A request that reads only one file can be answered from a check of that
// file alone (GetFile, GetRanked).
package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/types"
	"io/fs"
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/waitfor"
)

// defaultMaxClosed is the Limits.Closed used when the field is left zero.
const (
	defaultMaxClosed = 6

	// defaultMaxOpen is the Limits.Open used when the field is left zero.
	// It covers the files an editor session keeps open at once.
	defaultMaxOpen = 32
	// defaultMaxBytes is the Limits.Bytes used when the field is left zero.
	defaultMaxBytes = 6 << 20

	// maxFileCache bounds Engine.fc, the per-file disk-content cache (see
	// Engine.readFile): large enough to hold every file of the biggest
	// packages a session is likely to touch without materializing an
	// entire workspace's source in memory.
	maxFileCache = 4096
)

// SnapshotSource resolves the package a source file belongs to, or a
// package directly by its import path. It is satisfied by GraphSource, an
// adapter over *graph.Snapshot.
type SnapshotSource interface {
	// PackageForFile returns the import path, directory, and known non-test
	// Go files of the package containing path. ok is false if path is not
	// part of any known package.
	PackageForFile(path string) (pkgPath string, dir string, goFiles []string, ok bool)

	// PackageDir returns pkgPath's directory and known non-test Go files,
	// resolving it directly by import path rather than by one of its files
	// — see GetPackage, its only caller. ok is false if pkgPath is unknown.
	PackageDir(pkgPath string) (dir string, goFiles []string, ok bool)

	// IsRoot reports whether pkgPath is one of the workspace's own (root)
	// packages, as opposed to a standard library or module-cache
	// dependency. Used by a caller that wants to resolve a root package's
	// import through GetPackage rather than a separate, export-data-based
	// path — see internal/server's rootAwareImporter, its only caller.
	IsRoot(pkgPath string) bool
}

// Importer returns a types.ImporterFrom for resolving a recheck's
// dependencies, given the context the recheck itself is running under (the
// flight's own ctx, derived from the engine's
// lifecycle ctx, which is canceled if a flight no request is waiting on is
// superseded — see runRecheck's own call). Engine calls it once per recheck. Unlike the package being checked
// (parsed into a fresh *token.FileSet every recheck, since its content
// changes), the returned importer is expected to be a shared, long-lived
// value backed by its own persistent *token.FileSet and typecheck.Cache:
// gcexportdata.Read ties a decoded *types.Package's position data to
// whichever fset was active at decode time, so an implementation that wants
// decode work cached across rechecks must keep resolving into the same fset
// for as long as it keeps that cache. See typecheck.Cache's doc for the
// invalidation contract this implies. ctx lets an implementation recurse
// back into Engine (GetPackage) under this same recheck's own cancellation
// semantics, to resolve a root package's import through Engine's own cache
// instead of a separate path — see GetPackage's doc.
type Importer func(ctx context.Context) types.ImporterFrom

// Limits bounds what an Engine caches, and says from which size a unit is
// worth checking in two steps. A field left zero takes its default.
type Limits struct {
	// Closed is the number of packages without an open document kept cached
	// at once. The focused package is never evicted. Defaults to 6.
	Closed int
	// Open is the number of packages with an open document kept cached: an
	// editor asks about any of its open files at any time, and checking a
	// package again for that is slow. Defaults to 32.
	Open int
	// Bytes bounds the source of the packages cached, open or not, which
	// what a checked package holds grows with, at about 25 times its size.
	// Those without an open document go first. Defaults to 6 MiB.
	Bytes int
	// EarlyBytes is how much source a unit must hold beside its edited files
	// for their diagnostics to be published ahead of the whole unit's (see
	// Result.Subset). Defaults to 96 KiB.
	EarlyBytes int
}

// withDefaults returns limits with the defaults in place of what it leaves
// unset.
func withDefaults(limits *Limits) Limits {
	var out Limits
	if limits != nil {
		out = *limits
	}
	if out.Closed <= 0 {
		out.Closed = defaultMaxClosed
	}
	if out.Open <= 0 {
		out.Open = defaultMaxOpen
	}
	if out.Bytes <= 0 {
		out.Bytes = defaultMaxBytes
	}
	if out.EarlyBytes <= 0 {
		out.EarlyBytes = defaultEarlyBytes
	}
	return out
}

// Options configures an Engine. The zero value is valid: what is unset takes
// its default, and a nil OnResult simply disables result notifications.
type Options struct {
	// Limits, if set, replaces the default limits.
	Limits *Limits
	// OnResult, if set, is called after every successful (non-canceled)
	// recheck with a publishable summary of the result. Calls for the same
	// directory are serialized and strictly ordered by the recheck's
	// generation (see commitPublish): a slower-but-older recheck's call is
	// dropped rather than delivered after a faster-but-newer one's, as is the
	// call for a recheck of an open document that has changed since. OnResult
	// runs under dir's publish lock (dirState.pubMu) and must not call back
	// into Engine (Get, Invalidate, SetFocus, ...), synchronously or
	// otherwise, as that could deadlock against it.
	OnResult func(*Result)
	// PartialExpired, if set, reports whether the dependencies a partial
	// package (see CheckedPackage.Partial) was missing can be had by now, so
	// that it is checked again instead of being served from the cache.
	PartialExpired func() bool
	// GoVersion, if set, returns the Go version of the module enclosing
	// dir, such as "go1.26", which packages there are type-checked with.
	GoVersion func(dir string) string
	// Arch is the GOARCH packages are sized for, "" for go/types' own
	// assumption of amd64.
	Arch string
	// Logf receives what a background recheck has no caller to tell: that a
	// check panicked, and where. Defaults to log.Printf.
	Logf func(format string, args ...any)
	// Imports, if set, has a say in how imports resolve.
	Imports *ImportHooks
	// Declaring, if set, is typecheck.PathEncoder.Declaring, with which the
	// members a checked package reaches through another package's type are
	// traced to their declaring packages' own (see CheckedPackage.Declared).
	Declaring func(from, filename string) string
}

// ImportHooks are what an Engine's caller says and hears of the imports of a
// check. Each may be nil.
type ImportHooks struct {
	// Check returns the problems among paths, the imports of the unit of
	// package pkgPath in dir, before it is type-checked, whole or one file of
	// it. An import with a problem is not resolved. It must not call into
	// Engine.
	Check func(dir, pkgPath string, paths []string) map[string]ImportProblem
	// Rules is Check for a detached check, which looks up no imports: it
	// returns what the rules of [RuleProblems] say. It must not call into
	// Engine.
	Rules func(pkgPath string, paths []string) map[string]ImportProblem
	// Failed is told why resolving path failed, which the diagnostic then
	// leaves out.
	Failed func(path string, err error)
}

// pkgInfo is what Engine remembers about a unit once it has resolved the
// package it holds: its import path and the non-test Go files
// SnapshotSource reported for it (used to determine the package's name when
// re-listing the directory). For the external test variant, pkgPath carries
// externalTestPkgPathMarker and goFiles is empty (see
// GraphSource.PackageForFile and Engine.canonicalPackageName).
type pkgInfo struct {
	pkgPath string
	goFiles []string
}

// variant distinguishes which of a directory's (at most two) type-checked
// units a unitKey names. Before external test package support, a directory
// held at most one unit and dir alone was Engine's cache/dirs/jobs key; the
// directory's external "_test" package (see GraphSource.PackageForFile) is
// a second, independent unit over the same directory — different files,
// different pkgPath, its own recheck/cache/generation bookkeeping — so the
// key must carry which one a given entry is.
type variant int

// Variants a unitKey can name.
const (
	variantBase variant = iota
	variantExternalTest
	variantExcluded
)

// unitKey identifies one of Engine's type-checked units: a directory plus
// which variant of its package. See variant's doc.
type unitKey struct {
	dir     string
	variant variant
	file    string // the excluded file a variantExcluded unit is built for
}

// unitKeyFor returns the unitKey a PackageForFile result identifies: the
// external test variant if pkgPath carries externalTestPkgPathMarker (see
// GraphSource.PackageForFile and externalTestVariant), the base variant
// otherwise.
func unitKeyFor(pkgPath, dir string) unitKey {
	if _, file, ok := excludedVariant(pkgPath); ok {
		return unitKey{dir: dir, variant: variantExcluded, file: file}
	}
	if _, ok := externalTestVariant(pkgPath); ok {
		return unitKey{dir: dir, variant: variantExternalTest}
	}
	return unitKey{dir: dir, variant: variantBase}
}

// cacheEntry is one cached CheckedPackage plus its recency, for LRU
// eviction.
type cacheEntry struct {
	pkg      *CheckedPackage
	lastUsed time.Time
	// uses is the latest tally made of pkg for a file check, guarded by
	// Engine.mu.
	uses *useTally
}

// dirState tracks one unit's (a directory plus variant, see unitKey) recheck
// bookkeeping.
//
// running, pending, edited, depSeq, cancel and epoch govern only the
// background worker (see runBackground): running says it exists, pending
// that a recheck was requested since its current attempt began, edited that
// it owes the result of an edit to the unit's own files, depSeq counts
// dependency invalidations, and cancel supersedes the current attempt. epoch
// is bumped by startJob each time a new attempt begins, so a stale attempt's
// finish func can tell it must not clear a newer one's cancel func. None of
// this is touched by Get. invalGen is gen as of the latest invalidation: a
// check with a higher generation read its content after it.
//
// gen, doneGen, pubMu, and pubGen implement the two completion-ordering
// guards described on Engine.commitCache and Engine.commitPublish: gen is
// the last generation handed out by nextGen for this unit. Both
// request-driven and background rechecks share this counter, since they
// can complete in either order. doneGen (guarded by Engine.mu) is the
// highest generation whose cache write has been committed. pubGen (guarded
// by pubMu, a separate lock never held together with Engine.mu) is the
// highest generation whose Options.OnResult call has been made. Two
// separate gates are needed because computing a Result (Diagnostics reads
// files) and calling OnResult happen outside Engine.mu and can take
// unbounded time, so cache and publish ordering cannot be guaranteed by a
// single lock/check. Every other field is guarded by Engine.mu.
type dirState struct {
	cancel context.CancelFunc
	epoch  uint64

	running  bool
	pending  bool
	edited   bool
	depSeq   uint64
	invalGen uint64
	// depInvalGen is gen as of the last InvalidateDependency: no check up to
	// it publishes.
	depInvalGen uint64
	// seen is the hash of the content the background worker last read, and
	// seq counts how often that changed; guarded by Engine.mu.
	seen string
	seq  uint64
	// checking holds the unit's flights that have not returned; guarded by
	// Engine.mu.
	checking []*flight
	// early holds the files published ahead of their unit since its last full
	// publish, guarded by Engine.mu.
	early []string

	gen     uint64
	doneGen uint64

	pubMu  sync.Mutex
	pubGen uint64
}

// flight is one in-flight, detached recheck for a unitKey+contentHash pair,
// shared by every concurrent Get that would otherwise redundantly recheck
// the exact same content. See Engine.Get's doc for the design this exists
// for (deduplication) and Engine.runFlight for the detachment half of it.
// cp and err are only valid after done is closed. depSeq is the unit's
// dirState.depSeq when the flight started: a flight begun before a
// dependency changed is not joined. waiters and canceled are guarded by
// Engine.mu: waiters counts the requests waiting on the flight, which only
// Stop cancels while there is one. seq is dirState.seq when it started.
type flight struct {
	hash   string
	depSeq uint64
	done   chan struct{}
	cp     *CheckedPackage
	err    error

	ctx      context.Context
	cancel   context.CancelFunc
	waiters  int
	seq      uint64
	canceled bool
}

// ErrImportCycle is returned by Get and GetPackage, called from within a
// recheck, when waiting for the package would be waiting for that recheck.
var ErrImportCycle = errors.New("check: import cycle")

// callerKey is the context key under which a flight's context holds the
// flight, one per engine: engines do not wait for each other in circles.
type callerKey struct{ e *Engine }

// cancelLocked cancels fl's recheck. Callers must hold Engine.mu.
func (fl *flight) cancelLocked() {
	fl.canceled = true
	fl.cancel()
}

// Engine is an on-demand type checking engine over a workspace. Safe for
// concurrent use.
type Engine struct {
	snap        SnapshotSource
	reader      overlay.FileReader
	newImporter Importer
	opts        Options
	limits      Limits      // opts.Limits with the defaults filled in
	imports     ImportHooks // *opts.Imports, zero without one

	// ctx and cancel are the engine's own lifecycle context: every flight
	// (see runFlight) runs on ctx, not on any individual Get caller's
	// request ctx, so it keeps running to completion — and can still warm
	// the cache — after a caller stops waiting on it. cancel is called by
	// Stop, which is the only thing that ends a flight early.
	ctx    context.Context
	cancel context.CancelFunc

	// waits holds which flight's recheck is blocked on which other flight,
	// as resolving imports through GetPackage does.
	waits waitfor.Graph[*flight]

	// retired is set by both Retire and Stop. commit consults it to
	// suppress Options.OnResult for a recheck that completes after either —
	// see Retire's doc for why this, and not e.ctx cancellation, is what
	// stops a discarded Engine from publishing: cancellation only takes
	// effect at the next ctx check, so a recheck already past its last one
	// still reaches commit.
	retired atomic.Bool

	mu      sync.Mutex
	focus   string // directory of the focused package, "" if none — protects every variant of that directory from eviction, see evictLocked
	dirs    map[unitKey]pkgInfo
	cache   map[unitKey]*cacheEntry
	jobs    map[unitKey]*dirState
	flights map[unitKey]*flight
	// fileFlights holds, per unit, the latest file check (see fileFlight).
	fileFlights map[unitKey]*fileFlight
	// trace is the debug log, or nil (see SetTrace). answers counts
	// CountAnswer's calls by kind and outcome.
	trace   func(format string, args ...any)
	answers map[string]int
	// unitChecks and fileChecks count the checks of each kind that ran to
	// completion, see Checks.
	unitChecks, fileChecks atomic.Int64

	// goVersions holds the Go version each unit was last checked with, kept
	// when its cache entry is dropped (see OutdatedGoVersions).
	goVersions map[unitKey]string

	// parsed holds each unit's latest parse, keyed by path, for reuse by the
	// next one (see parseUnit). A map stored here is never mutated. nextBase
	// and baseEpoch are the token base allocator (see reserveBases).
	parsed    map[unitKey]map[string]*parsedFile
	nextBase  int
	baseEpoch uint64

	// edited counts the units whose background worker owes the result of an
	// edit; idle is closed while it is zero, since settled. depSlots bounds how
	// many dependency rechecks run at once. See awaitEdited.
	edited   int
	idle     chan struct{}
	settled  time.Time
	depSlots chan struct{}

	// stat is os.Stat, or what SetStat replaced it with.
	stat func(path string) (fs.FileInfo, error)

	// previous is guarded by mu.
	previous previousCheck

	// fcMu guards fc, the per-file disk-content cache backing readFile, and
	// meta, what is derived from each file's content (see fileMeta). A
	// separate lock from mu: readFile is called from inside a recheck
	// (parseFiles, contentHash), which never holds mu, and giving it its
	// own lock keeps a slow disk read from contending with Get's own
	// bookkeeping on unrelated directories.
	fcMu     sync.Mutex
	fc       map[string]fileCacheEntry
	meta     map[string]fileMeta
	listings map[string]dirListing // guarded by fcMu

	// pendingWG counts every background worker (scheduleLocked Adds,
	// runBackground Dones) and every flight (startFlightLocked Adds,
	// runFlight Dones) that has not finished. Wait blocks on it;
	// Stop does not, by design (see Stop's own doc), so this exists to give
	// a caller that must know no recheck can still be touching anything — a
	// test cleanup about to delete the temp directories one could still be
	// reading from or writing to, say — a way to block until that holds.
	// Flights must be counted too, not just workers: a flight observes
	// e.ctx only at runRecheck's own checkpoints, so Stop returning says
	// nothing about whether one is still running.
	pendingWG sync.WaitGroup
}

// New returns an Engine that resolves files to packages via snap, reads
// content via reader, and builds a dependency importer via imp for every
// recheck.
func New(snap SnapshotSource, reader overlay.FileReader, imp Importer, opts Options) *Engine {
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	var imports ImportHooks
	if opts.Imports != nil {
		imports = *opts.Imports
	}
	ctx, cancel := context.WithCancel(context.Background())
	idle := make(chan struct{})
	close(idle)
	return &Engine{
		snap:        snap,
		reader:      reader,
		newImporter: imp,
		stat:        os.Stat,
		opts:        opts,
		limits:      withDefaults(opts.Limits),
		imports:     imports,
		ctx:         ctx,
		cancel:      cancel,
		dirs:        make(map[unitKey]pkgInfo),
		cache:       make(map[unitKey]*cacheEntry),
		jobs:        make(map[unitKey]*dirState),
		flights:     make(map[unitKey]*flight),
		fileFlights: make(map[unitKey]*fileFlight),
		fc:          make(map[string]fileCacheEntry),
		meta:        make(map[string]fileMeta),
		listings:    make(map[string]dirListing),
		parsed:      make(map[unitKey]map[string]*parsedFile),
		goVersions:  make(map[unitKey]string),
		nextBase:    1,
		idle:        idle,
		depSlots:    make(chan struct{}, max(1, runtime.NumCPU()/4)),
	}
}

// SetFocus marks the package containing filePath as focused, exempting it
// from LRU eviction until the next SetFocus call. A filePath SnapshotSource
// does not recognize is a no-op.
func (e *Engine) SetFocus(filePath string) {
	pkgPath, dir, goFiles, ok := e.snap.PackageForFile(filePath)
	if !ok {
		return
	}
	e.mu.Lock()
	e.focus = dir
	e.dirs[unitKeyFor(pkgPath, dir)] = pkgInfo{pkgPath: pkgPath, goFiles: goFiles}
	e.mu.Unlock()
}

// Get returns the current CheckedPackage for the package containing
// filePath, type-checking it if the cache is missing or stale. Unlike a
// background recheck, it is never superseded: a concurrent Invalidate for
// the same directory cannot cancel a check a Get is waiting on.
//
// The recheck itself is deduplicated and detached: concurrent Gets for the
// same (unitKey, contentHash) join one shared flight (see runFlight)
// instead of each racing a redundant check, and that flight runs on the
// engine's own lifecycle ctx — never on any one caller's request ctx — so
// it runs to completion and commits to the cache no matter which callers, if
// any, are still waiting on it when they stop waiting. The one exception is a
// flight no caller waits for whose content an edit has replaced since it
// started: nothing can ask for its result, so it is canceled. This is
// what makes Get immune to an editor that cancels every hover on the next
// cursor move: that no longer prevents a slow first check from ever
// finishing, because the check keeps running in the background and the
// next request hits a warm cache instead of restarting from scratch. The
// only thing that can make Get itself return early is ctx — the request's
// own context, canceled by $/cancelRequest or a dropped connection: a
// waiter whose ctx is canceled stops waiting and returns ctx.Err()
// immediately, without affecting the flight it was joined to.
//
// Because a request-driven flight and a background recheck for the same
// directory can finish in either order, and because two flights racing an
// in-place edit (a new contentHash starts a fresh flight rather than
// joining a stale one — see cachedOrFlight) can also finish in either
// order, a flight's result is still gated by the generation guard in
// commit before it is cached or published; a waiter that does not hit
// ctx.Done() first always gets back the CheckedPackage its flight
// computed, regardless of that guard.
func (e *Engine) Get(ctx context.Context, filePath string) (*CheckedPackage, error) {
	// Checked up front so an already-canceled request fails before any
	// hashing work, and deterministically: the select below races
	// ctx.Done() against fl.done, and with both ready it picks either.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pkgPath, dir, goFiles, ok := e.snap.PackageForFile(filePath)
	if !ok {
		return nil, fmt.Errorf("check: %s is not part of a known package", filePath)
	}
	return e.getUnit(ctx, unitKeyFor(pkgPath, dir), pkgInfo{pkgPath: pkgPath, goFiles: goFiles}, dir)
}

// GetPackage is Get's counterpart for a caller that already knows the
// package it wants by import path rather than by one of its files — used to
// resolve a ROOT package another root package imports through this same
// Get/commit cache (see SnapshotSource.PackageDir and
// internal/server's rootAwareImporter, its only caller) instead of a
// separate, export-data-based path that has no persistent cache for a root
// package and so re-source-checks its whole transitive closure on every
// query — the cause of a warm cross-package hover/definition hang this
// exists to fix. Semantics otherwise match Get exactly: dedup, detachment,
// and caching all go through the identical unitKey/flight machinery, since
// both ultimately just name a unit to check.
//
// A caller invoking this from inside its own recheck's Importer (the
// intended use) does so safely: Go forbids import cycles, so the package
// graph reachable this way is always a DAG, and this never holds e.mu across
// its own blocking wait (see getUnit) — it only ever joins or starts a
// flight for a DIFFERENT unitKey than the one already running, on its own
// goroutine, exactly like any other Get.
func (e *Engine) GetPackage(ctx context.Context, pkgPath string) (*CheckedPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, file, ok := excludedVariant(pkgPath); ok {
		cp, err := e.Get(ctx, file)
		if err == nil && cp.excludedFile != file {
			return nil, fmt.Errorf("check: build constraints do not exclude %s", file)
		}
		return cp, err
	}
	dir, goFiles, ok := e.snap.PackageDir(pkgPath)
	if !ok {
		return nil, fmt.Errorf("check: %s is not a known package", pkgPath)
	}
	return e.getUnit(ctx, unitKeyFor(pkgPath, dir), pkgInfo{pkgPath: pkgPath, goFiles: goFiles}, dir)
}

// getUnit is Get's and GetPackage's shared implementation: it records pi
// under key, resolves and hashes key's current files, serves an unchanged
// cache hit directly, and otherwise joins or starts key's flight and waits
// for it (or ctx) — see Get's own doc for the full deduplication/detachment
// contract this implements.
func (e *Engine) getUnit(ctx context.Context, key unitKey, pi pkgInfo, dir string) (*CheckedPackage, error) {
	e.mu.Lock()
	e.dirs[key] = pi
	e.mu.Unlock()

	src, err := e.readUnit(pi, dir)
	if err != nil {
		return nil, err
	}

	cp, fl := e.cachedOrFlight(key, src.hash)
	if cp != nil {
		return cp, nil
	}
	return e.waitUnit(ctx, key, fl)
}

// waitUnit returns what fl, joined by the caller, computes, unless ctx ends
// first.
func (e *Engine) waitUnit(ctx context.Context, key unitKey, fl *flight) (*CheckedPackage, error) {
	defer e.leaveUnit(key, fl)
	// A recheck waiting here is itself a flight others may wait for.
	if caller, ok := ctx.Value(callerKey{e}).(*flight); ok {
		done, ok := e.waits.Wait(caller, fl, fl.done, ctx.Done())
		if !ok {
			return nil, fmt.Errorf("check: %s: %w", key.dir, ErrImportCycle)
		}
		defer done()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-fl.done:
		return fl.cp, fl.err
	}
}

// requestFlightLocked joins or starts the flight checking key at hash for a
// request, which leaves it with leaveUnit. Callers must hold e.mu.
func (e *Engine) requestFlightLocked(key unitKey, hash string) *flight {
	fl := e.joinableLocked(key, hash)
	if fl == nil {
		fl = e.startFlightLocked(key, hash)
	}
	fl.waiters++
	return fl
}

// leaveUnit stops counting a request as waiting for fl, if there is one. A
// flight no request waits for any more, of content that has been replaced
// since it started, is canceled.
func (e *Engine) leaveUnit(key unitKey, fl *flight) {
	if fl == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	fl.waiters--
	if st := e.jobStateLocked(key); fl.waiters == 0 && st.seq != fl.seq && st.seen != fl.hash {
		fl.cancelLocked()
	}
}

// expired reports whether cp is partial and need not be any longer.
func (e *Engine) expired(cp *CheckedPackage) bool {
	return cp.partial && e.opts.PartialExpired != nil && e.opts.PartialExpired()
}

// cachedOrFlight returns key's cached package if it holds hash, and otherwise
// the flight checking hash: the running one, or a new one, joined for the
// caller, which leaves it with leaveUnit.
//
// The cache and the flights are consulted under one lock. A flight commits
// before it is removed, so a caller that looked them up separately could miss
// both and check the package a second time.
//
// hash is checked, not just key, because an edit that lands mid-flight changes
// it, and must start its own flight rather than join one committed to stale
// content. A flight for an older hash runs on while a request waits for it,
// and its commit loses to the newer flight's by commit's generation guard.
func (e *Engine) cachedOrFlight(key unitKey, hash string) (*CheckedPackage, *flight) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if entry, ok := e.cache[key]; ok && entry.pkg.contentHash == hash && !e.expired(entry.pkg) {
		entry.lastUsed = time.Now()
		return entry.pkg, nil
	}
	return nil, e.requestFlightLocked(key, hash)
}

// joinableLocked returns key's running flight if it checks hash against the
// current dependencies and has not been canceled, nil otherwise. Callers
// must hold e.mu.
func (e *Engine) joinableLocked(key unitKey, hash string) *flight {
	fl, ok := e.flights[key]
	if !ok || fl.hash != hash || fl.canceled || fl.depSeq != e.jobStateLocked(key).depSeq {
		return nil
	}
	return fl
}

// startFlightLocked starts a recheck of key at hash and records it as key's
// flight. Callers must hold e.mu.
func (e *Engine) startFlightLocked(key unitKey, hash string) *flight {
	ctx, cancel := context.WithCancel(e.ctx)
	st := e.jobStateLocked(key)
	fl := &flight{hash: hash, depSeq: st.depSeq, seq: st.seq, done: make(chan struct{}), cancel: cancel}
	fl.ctx = context.WithValue(ctx, callerKey{e}, fl)
	e.flights[key] = fl
	st.checking = append(st.checking, fl)
	e.pendingWG.Add(1)
	go e.runFlight(key, fl)
	return fl
}

// runFlight runs key's recheck to completion on fl.ctx — derived from the
// engine's own lifecycle context, never from any Get caller's request ctx —
// removes fl from e.flights unless a newer flight has since replaced it
// there, and broadcasts the result to everyone waiting on fl.done. Recovers
// a panic from the recheck so a bug there fails every current waiter with an
// error instead of crashing the whole process: unlike a synchronous
// per-request call, this goroutine is not covered by
// rpc.Server.callRequestHandler's own panic recovery, since it can outlive
// the request that started it.
func (e *Engine) runFlight(key unitKey, fl *flight) {
	defer e.pendingWG.Done()
	defer func() {
		if r := recover(); r != nil {
			fl.cp, fl.err = nil, fmt.Errorf("check: panic during recheck of %s: %v", key.dir, r)
			// A background recheck has no caller to report it to.
			e.opts.Logf("%v\n%s", fl.err, debug.Stack())
		}
		e.mu.Lock()
		if cur, ok := e.flights[key]; ok && cur == fl {
			delete(e.flights, key)
		}
		st := e.jobStateLocked(key)
		st.checking = slices.DeleteFunc(st.checking, func(other *flight) bool { return other == fl })
		e.mu.Unlock()
		fl.cancel()
		close(fl.done)
	}()
	fl.cp, fl.err = e.runRecheck(fl.ctx, key)
}

// jobStateLocked returns key's dirState, creating it if necessary. Callers
// must hold e.mu.
func (e *Engine) jobStateLocked(key unitKey) *dirState {
	st, ok := e.jobs[key]
	if !ok {
		st = &dirState{}
		e.jobs[key] = st
	}
	return st
}

// startJob cancels any background attempt already running for key,
// registers a new cancelable context derived from parent, and returns it
// along with a finish func the caller must invoke when the attempt
// completes. finish is a no-op if a newer attempt has since superseded this
// one. This is used only for background rechecks; Get does not call it.
//
// If e.ctx is already canceled — Stop has already run — the returned context
// is pre-canceled and never registered, so runRecheck rejects it at its very
// first check and nothing reaches Options.OnResult once Stop has returned.
func (e *Engine) startJob(parent context.Context, key unitKey) (context.Context, func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.startJobLocked(parent, key)
}

// startJobLocked is startJob for a caller holding e.mu.
func (e *Engine) startJobLocked(parent context.Context, key unitKey) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	if e.ctx.Err() != nil {
		cancel()
		return ctx, func() {}
	}
	st := e.jobStateLocked(key)
	if st.cancel != nil {
		st.cancel()
	}
	st.epoch++
	myEpoch := st.epoch
	st.cancel = cancel

	finish := func() {
		cancel()
		e.mu.Lock()
		if s, ok := e.jobs[key]; ok && s.epoch == myEpoch {
			s.cancel = nil
		}
		e.mu.Unlock()
	}
	return ctx, finish
}

// nextGen assigns and returns key's next monotonic generation number,
// creating its dirState if necessary. runRecheck calls this once per
// recheck, right before it starts reading file content: checks of different
// content for one unit can run concurrently (a request's is never canceled)
// and finish in either order, so commit's completion-ordering guard uses gen
// — not completion order — to tell which of them reflects newer content.
func (e *Engine) nextGen(key unitKey) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.jobStateLocked(key)
	st.gen++
	return st.gen
}

// commit caches cp for key and, if configured, publishes it via
// Options.OnResult, honoring key's completion-ordering guards on both
// steps. gen, assigned by nextGen when the recheck started reading
// content, stands in for completion order: a request-driven Get and a
// background recheck for the same unit no longer cancel each other
// and so can complete in either order, and a slower-but-older recheck's
// result must not clobber a faster-but-newer one's — neither in the cache
// (commitCache) nor, independently, in what gets published (commitPublish;
// gating only the cache write is not enough, since computing and
// publishing a Result run outside Engine.mu and can take unbounded time).
//
// The cache write always happens, even after Retire: it is harmless on an
// engine about to be discarded, and a Get waiter joined to this recheck's
// flight reads fl.cp directly rather than going back through the cache (see
// Get's doc), so skipping it would save nothing. Only the OnResult publish
// is suppressed once e.retired is set — see Retire's doc.
func (e *Engine) commit(key unitKey, gen uint64, cp *CheckedPackage) {
	st, ok := e.commitCache(key, gen, cp)
	if !ok || e.opts.OnResult == nil || e.retired.Load() {
		return
	}
	e.commitPublish(gen, st, cp)
}

// commitCache stores cp in key's cache slot under e.mu, evicting the least
// recently used non-focused entry if the cache is at capacity, unless a
// recheck with a higher generation for key has already committed. ok is
// false, and nothing is written, if gen is stale. st is key's dirState, for
// a subsequent commitPublish call.
func (e *Engine) commitCache(key unitKey, gen uint64, cp *CheckedPackage) (st *dirState, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st = e.jobStateLocked(key)
	if gen < st.doneGen {
		return st, false
	}
	st.doneGen = gen
	if old := e.cache[key]; old != nil {
		e.keepReplacedLocked(key, old.pkg, cp.contentHash)
	}
	e.cache[key] = &cacheEntry{pkg: cp, lastUsed: time.Now()}
	if cp.pkg != nil {
		e.goVersions[key] = cp.pkg.GoVersion()
	}
	// The unit answers for what a file check of it did.
	if fl := e.fileFlights[key]; fl != nil && fl.hash == cp.contentHash && fl.waiters == 0 {
		e.dropFileCheckLocked(key, fl)
	}
	e.evictLocked(key)
	return st, true
}

// commitPublish computes cp's publishable Result and calls Options.OnResult
// with it, serialized and generation-ordered via st.pubMu — a lock
// dedicated to this purpose and never held together with e.mu, since
// Diagnostics reads files and OnResult publishes to the LSP client, neither
// of which may run while holding e.mu. A call whose gen is lower than the
// highest generation already published for key is dropped without calling
// OnResult: because commitCache's gate alone only orders the cache write,
// an older-but-slower recheck that already passed it can still be
// mid-flight here (e.g. still computing Diagnostics) when a newer-but-
// faster recheck has already published; without this second gate it would
// publish after it, leaving the editor showing stale diagnostics until the
// next edit. A result that is overtaken or outdated is dropped too.
func (e *Engine) commitPublish(gen uint64, st *dirState, cp *CheckedPackage) {
	diags := Diagnostics(cp, e.reader)
	result := newResult(cp, diags)
	if cp.excludedFile != "" {
		restrictToFile(result, cp, diags)
	}
	if e.overtaken(gen, st) {
		return
	}

	st.pubMu.Lock()
	defer st.pubMu.Unlock()
	if gen < st.pubGen || e.outdated(cp) {
		return
	}
	st.pubGen = gen
	e.mu.Lock()
	st.early = nil
	e.mu.Unlock()
	e.opts.OnResult(result)
}

// overtaken reports whether InvalidateDependency dropped st's unit after the
// check numbered gen started. The recheck it scheduled publishes instead.
func (e *Engine) overtaken(gen uint64, st *dirState) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return gen <= st.depInvalGen
}

// outdated reports whether a document open in the editor no longer holds the
// content cp was checked against. Only open documents are compared: their
// every change is followed by an Invalidate, whose recheck publishes instead.
func (e *Engine) outdated(cp *CheckedPackage) bool {
	oc, ok := e.reader.(openChecker)
	if !ok {
		return false
	}
	for path, text := range cp.texts {
		if !oc.IsOpen(path) {
			continue
		}
		if cur, err := e.reader.ReadFile(path); err != nil || !bytes.Equal(cur, text) {
			return true
		}
	}
	return false
}

// Retire cancels every unit's background recheck, same as Stop, but —
// unlike Stop — does not cancel e.ctx, so a check a request is waiting on
// keeps running to completion instead of failing that Get with ctx.Err().
//
// This is for a caller that discards e for a fresh Engine (e.g. over a new
// import graph snapshot) but must stop e from publishing afterward without
// aborting request work already in flight against it: e.retired makes commit
// suppress the OnResult publish of every recheck that completes after Retire
// returns (see commit's doc), and canceling the background attempts stops
// their workers, which in turn cancel the flights no request is waiting on.
//
// Safe to call more than once.
func (e *Engine) Retire() {
	e.retired.Store(true)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopBackgroundLocked()
}

// Stop fully shuts e down: it cancels every unit's background recheck and
// cancels e.ctx — which every flight's ctx derives from — canceling every
// check currently in progress. A flight's detachment (see Get's doc) is only
// from any single requester's ctx, not from the engine's own lifetime: Stop
// still reclaims it. See Retire for the alternative that stops background
// publishing without aborting in-flight request-driven work.
//
// Cancellation alone cannot promise that nothing publishes after Stop
// returns: a flight observes its ctx only at runRecheck's own checkpoints,
// so one already past its last check still reaches commit. Stop therefore
// also marks e retired, which is what commit consults to suppress
// Options.OnResult — so nothing publishes diagnostics computed against a
// graph the caller has already discarded.
// Safe to call more than once.
//
// Stop deliberately does not wait for an already-running recheck's I/O to
// actually finish (cancellation only takes effect at runRecheck's next
// ctx.Err() check, not instantaneously) — a caller that needs that
// guarantee, e.g. before deleting the temp directories a recheck's disk
// reads or dependency-export writes could still be touching, should call
// Wait after Stop.
func (e *Engine) Stop() {
	e.retired.Store(true)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel()
	e.stopBackgroundLocked()
}

// stopBackgroundLocked drops every pending background recheck and supersedes
// the running ones. Callers must hold e.mu.
func (e *Engine) stopBackgroundLocked() {
	for _, st := range e.jobs {
		st.pending = false
		if st.cancel != nil {
			st.cancel()
		}
	}
}

// Wait blocks until every recheck already scheduled or running when it was
// called has finished — background ones and request-driven flights
// alike — i.e. until none can still be reading or writing
// anything. It does not itself cancel or stop anything; call Stop first,
// so no new work can start after Wait begins (Wait does not block a
// concurrent Invalidate or Get from starting some, which it would then
// never observe).
func (e *Engine) Wait() {
	e.pendingWG.Wait()
}

// evictLocked drops the least recently used packages until those without an
// open document are within limits.Closed, those with one within limits.Open
// and all of them within limits.Bytes of source, those without one going
// first. It keeps added, which was just cached, and the focused package.
// Callers must hold e.mu.
func (e *Engine) evictLocked(added unitKey) {
	oc, _ := e.reader.(openChecker)
	var open, closed []unitKey
	bytes := 0
	for key, entry := range e.cache {
		bytes += entry.pkg.sourceBytes()
		if oc != nil && hasOpenFile(oc, entry.pkg) {
			open = append(open, key)
		} else {
			closed = append(closed, key)
		}
	}
	bytes = e.trimLocked(closed, e.limits.Closed, bytes, added)
	e.trimLocked(open, e.limits.Open, bytes, added)
}

// trimLocked evicts the least recently used of keys while more than limit are
// left or the cache, holding bytes of source, is over limits.Bytes, sparing
// added and the focused package. It returns the source the cache then holds.
func (e *Engine) trimLocked(keys []unitKey, limit, bytes int, added unitKey) int {
	excess := len(keys) - limit
	if excess <= 0 && bytes <= e.limits.Bytes {
		return bytes
	}
	slices.SortFunc(keys, func(a, b unitKey) int { return e.cache[a].lastUsed.Compare(e.cache[b].lastUsed) })
	for _, key := range keys {
		if excess <= 0 && bytes <= e.limits.Bytes {
			break
		}
		if key == added || key.dir == e.focus {
			continue
		}
		bytes -= e.cache[key].pkg.sourceBytes()
		delete(e.cache, key)
		delete(e.parsed, key)
		delete(e.fileFlights, key)
		e.dropPreviousLocked(key.dir)
		excess--
	}
	return bytes
}

// sourceBytes returns the size of the source cp was checked from.
func (cp *CheckedPackage) sourceBytes() int {
	n := 0
	for _, text := range cp.texts {
		n += len(text)
	}
	return n
}

// hasOpenFile reports whether the editor has a file of cp open.
func hasOpenFile(oc openChecker, cp *CheckedPackage) bool {
	for path := range cp.texts {
		if oc.IsOpen(path) {
			return true
		}
	}
	return false
}
