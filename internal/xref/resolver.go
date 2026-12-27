package xref

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"log"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// Location identifies a span in a source file, in the byte-column
// coordinate system documented in the package doc.
type Location struct {
	File   string
	Line   uint32
	Col    uint32
	EndCol uint32
}

// SymbolInfo describes one workspace/symbol result.
type SymbolInfo struct {
	Name      string
	Kind      uint8  // one of the index.Kind* constants recorded in the facts blob
	Container string // defining package's import path
	Location  Location
}

// Resolver answers cross-reference queries over db's per-root index, cas's
// content-addressed blobs, and snap's import graph. A Resolver decodes
// export data through one shared internal/typecheck.Cache and
// token.FileSet pair, reused across every query for its lifetime so a
// repeat query (or a later query touching the same package) never
// re-decodes what an earlier one already did (see resolveNamed's doc and
// exportCache below). That pair is discarded and replaced wholesale, never
// piecemeal, once its retained blob bytes cross exportCacheBytes --
// mirroring internal/depcheck's exportResolver (see exportCache's doc) --
// so unbounded growth across a long session is bounded the same way
// r.units already bounds the raw facts/export blob cache.
type Resolver struct {
	db   *store.DB
	cas  *store.CAS
	snap *graph.Snapshot

	// cacheMu guards fset/cache against the coarse whole-pair reset
	// exportCache performs when exportCacheBytes is exceeded: every read or
	// replacement of either field goes through it, so a query already
	// mid-decode against one generation of the pair never observes the
	// other's fset (see typecheck.Cache's own doc on why fset and cache
	// must never be discarded independently). It protects only the two
	// field values themselves -- decoding through a returned (fset, cache)
	// pair runs unlocked afterward, exactly like exportResolver.resolve.
	cacheMu           sync.Mutex
	fset              *token.FileSet
	cache             *typecheck.Cache
	exportCacheBytes  int64
	exportCacheResets int64 // exportCache's own reset count; see exportCacheResetCount

	units *unitCache
	// methods serves ownMethodEntries, which units cannot: it keeps no Index.
	methods methodCache

	// deps and methodSets reach the packages the facts index does not cover;
	// either may be nil (see WithDependencies and WithMethodSets).
	deps       Dependencies
	methodSets MethodSets

	// implementingTypesMemo/embeddingInterfacesMemo/implementedInterfacesMemo/
	// interfacesSatisfiedByMethodMemo memoize Implementation/References' own
	// candidate-confirmation loops (see implementation.go's wrappers around
	// each of their *Confirm namesakes): the sound name-based LookupMethod
	// shortlist plus fingerprint/decode confirmation those functions run is
	// deterministic for a given queried type's identity, so a repeat query
	// (or a different query that happens to land on the same interface or
	// concrete type) reuses the prior result instead of re-running it.
	// Bounded by confirmMemoCapacity, cleared by Invalidate (see its doc). A
	// stored value can never straddle two exportCache generations: pinExportCache
	// (see its doc) guarantees every decode belonging to one query shares a
	// single (fset, cache) pair, so a memoized result reflects exactly one
	// generation's type identity, never a mix.
	implementingTypesMemo           *confirmMemo[candidateKey, candidateOccurrences]
	embeddingInterfacesMemo         *confirmMemo[candidateKey, candidateOccurrences]
	implementedInterfacesMemo       *confirmMemo[candidateKey, candidateOccurrences]
	interfacesSatisfiedByMethodMemo *confirmMemo[methodMemoKey, []resolvedSymbol]
	confirmRuns                     atomic.Int64 // confirmation-run counter; see confirmRunCount

	fileToPkg     map[string]string
	dirToPkg      map[string]string
	pkgPathByHash map[uint64]string

	root     string // snap.Dir(); the base a relative-format stored path joins onto
	relative bool   // whether db's UnitPointers and cas's blobs store paths relative to root

	logger *log.Logger // server-side diagnostics only; see SetLogger

	// decodeFailureLogged records which pkgPaths a decode failure has
	// already been logged for (see logDecodeFailureOnce), so r.cache's own
	// decode-failure cache -- which serves the SAME cached error on every
	// later resolveNamed/resolveMethodFunc call for a pkgPath that never
	// successfully decodes (see typecheck.Cache's doc) -- does not turn
	// into one log line per query.
	decodeFailureLogged sync.Map // pkgPath (string) -> struct{}

	liveSignatures sync.Map // fingerprint (uint64) -> canonical text; see liveFingerprint
}

// Option configures optional Resolver behavior beyond New's required
// arguments, following the same functional-options shape as
// internal/rpc.Option.
type Option func(*Resolver)

// WithUnitCacheBytes overrides r.units' default total-byte bound
// (defaultUnitCacheBytes) with n. Callers with an unusually large or small
// memory budget for a session (e.g. an E2E test asserting eviction
// behavior against a small bound) use this instead of the default; every
// other caller gets defaultUnitCacheBytes by not passing this Option.
func WithUnitCacheBytes(n int64) Option {
	return func(r *Resolver) {
		r.units = newUnitCache(n)
	}
}

// WithExportCacheBytes overrides r's default gcexportdata decode-cache
// bound (defaultExportCacheBytes) with n. Same rationale as
// WithUnitCacheBytes; a test asserting exportCache's coarse-reset eviction
// behavior needs a bound small enough to cross at fixture scale, which
// defaultExportCacheBytes deliberately is not.
func WithExportCacheBytes(n int64) Option {
	return func(r *Resolver) {
		r.exportCacheBytes = n
	}
}

// WithConfirmMemoCapacity overrides r's default candidate-confirmation memo
// bound (confirmMemoCapacity, applied to all four of
// implementingTypesMemo/embeddingInterfacesMemo/implementedInterfacesMemo/
// interfacesSatisfiedByMethodMemo) with n entries. Same rationale as
// WithUnitCacheBytes/WithExportCacheBytes: a test asserting LRU eviction
// needs a cap small enough to cross at fixture scale.
func WithConfirmMemoCapacity(n int) Option {
	return func(r *Resolver) {
		r.implementingTypesMemo = newConfirmMemo[candidateKey, candidateOccurrences](n)
		r.embeddingInterfacesMemo = newConfirmMemo[candidateKey, candidateOccurrences](n)
		r.implementedInterfacesMemo = newConfirmMemo[candidateKey, candidateOccurrences](n)
		r.interfacesSatisfiedByMethodMemo = newConfirmMemo[methodMemoKey, []resolvedSymbol](n)
	}
}

// New returns a Resolver over db's per-root index, cas's content-addressed
// blobs, and snap's import graph. relative must match the
// internal/index.Options.RelativePaths value they were built or reindexed
// with (see internal/server.RelativeIndexPaths, the source of truth for
// that decision): it tells New whether a stored file path needs joining
// back onto snap.Dir() to become the absolute path every Location this
// Resolver returns must carry.
func New(db *store.DB, cas *store.CAS, snap *graph.Snapshot, relative bool, opts ...Option) *Resolver {
	fileToPkg := make(map[string]string)
	dirToPkg := make(map[string]string, len(snap.Packages))
	pkgPathByHash := make(map[uint64]string, len(snap.Packages))
	for path, pkg := range snap.Packages {
		pkgPathByHash[store.Hash(path)] = path
		// fileToPkg/dirToPkg deliberately index root (workspace) packages
		// only, even though snap.Packages also carries the whole transitive
		// closure (module dependencies and the standard library — see
		// internal/graph's loadMode doc): the facts index this Resolver
		// reads from only ever covers schedulable packages
		// (internal/index/scheduler.go's schedulableRoot: every root package,
		// plus each one's own external "_test" package, if it has one), so a
		// genuine dependency file's own pkgPath would resolve here only to
		// send resolveAt straight into a GetUnit call that can never
		// succeed. Excluding it here instead makes pkgPathForFile report
		// "not part of any known package" for a dependency file exactly like
		// it already does for a genuinely unresolvable one (e.g. a testdata
		// fixture) — the same ordinary, low-noise miss
		// internal/server.definitionFallback's ad-hoc
		// CheckedPackage/SamePackageDefinition/DependencyDefinition chain
		// already answers on its own, rather than a wrapped "read facts for
		// X: store: not found" that reads like a genuine index failure for
		// what is, for every dependency file, an entirely expected outcome.
		if pkg.Root {
			for _, f := range pkg.GoFiles {
				fileToPkg[f] = path
			}
			dirToPkg[pkg.Dir] = path
			continue
		}
		// A directory's external "_test" package (isExternalTestOfRoot) gets
		// its own fileToPkg entries, under its own distinct pkgPath — never
		// a dirToPkg entry, for the identical misrouting reason
		// internal/server.setWorkspace's own copy of this exclusion
		// documents: it can share pkg.Dir with the base package it tests, so
		// only files the graph already positively knows to be its own
		// (pkg.GoFiles, from a real go/packages node) are added.
		if isExternalTestOfRoot(snap, pkg) {
			for _, f := range pkg.GoFiles {
				fileToPkg[f] = path
			}
		}
	}
	r := &Resolver{
		db:                              db,
		cas:                             cas,
		snap:                            snap,
		fset:                            token.NewFileSet(),
		cache:                           typecheck.NewCache(),
		exportCacheBytes:                defaultExportCacheBytes,
		units:                           newUnitCache(defaultUnitCacheBytes),
		implementingTypesMemo:           newConfirmMemo[candidateKey, candidateOccurrences](confirmMemoCapacity),
		embeddingInterfacesMemo:         newConfirmMemo[candidateKey, candidateOccurrences](confirmMemoCapacity),
		implementedInterfacesMemo:       newConfirmMemo[candidateKey, candidateOccurrences](confirmMemoCapacity),
		interfacesSatisfiedByMethodMemo: newConfirmMemo[methodMemoKey, []resolvedSymbol](confirmMemoCapacity),
		fileToPkg:                       fileToPkg,
		dirToPkg:                        dirToPkg,
		pkgPathByHash:                   pkgPathByHash,
		root:                            snap.Dir(),
		relative:                        relative,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// unitBlob loads and decodes pkgHash's current [store.UnitBlob] via db's
// UnitPointer and cas, serving a repeat call for the same content from
// r.units instead of re-reading and re-decoding the CAS blob. The error it
// returns always wraps [store.ErrNotFound] when pkgHash has no usable data,
// with a message distinguishing which of the two ways that can happen: no
// [store.UnitPointer] recorded at all (pkgHash was never indexed), or one
// recorded whose BlobKey names a blob no longer present in the CAS — a
// dangling pointer, e.g. left by a [store.CAS.GC] pass whose mark set could
// not read this database in time (see its own safety doc); internal/index's
// processUnit and packageChanged both now detect and repair this case on
// the write side, so it should self-heal on the next Build/Reindex/
// RevalidateStale rather than recur. A canceled ctx surfaces as ctx's own
// error (see [store.DB.GetUnit] and [store.CAS.Get]), letting a caller
// distinguish a real cancellation from an ordinary "not found" miss.
//
// db.GetUnit's own bbolt read always runs first, even on what turns out to
// be a cache hit: it is the only way to learn pkgHash's CURRENT BlobKey,
// which is what r.units is keyed by (see its doc) — cheap relative to the
// os.ReadFile plus decode a cache hit then goes on to skip.
func (r *Resolver) unitBlob(ctx context.Context, pkgHash uint64) (store.UnitBlob, error) {
	if u, ok := unsavedFrom(ctx).unit(pkgHash); ok {
		return u, nil
	}
	pin, pinned := ctx.Value(exportCachePinKey{}).(exportCachePin)
	if pinned && ctx.Err() == nil {
		if u, ok := r.pinnedBlob(pin, pkgHash); ok {
			return u, nil
		}
	}
	ptr, err := r.db.GetUnit(ctx, pkgHash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.UnitBlob{}, fmt.Errorf("xref: no facts recorded for %s: %w", r.pkgPathForHash(pkgHash), store.ErrNotFound)
		}
		return store.UnitBlob{}, err
	}
	if pinned {
		pin.blobKeys.Store(pkgHash, ptr.BlobKey)
	}
	if u, ok := r.units.get(ptr.BlobKey); ok {
		return u, nil
	}
	blob, err := r.readBlob(ctx, pkgHash, ptr.BlobKey)
	if err != nil {
		return store.UnitBlob{}, err
	}
	// Only what r.units keeps is decoded: the index sections of a large
	// package take longer to decode than the query to answer.
	facts, export, err := store.UnitFactsAndExport(blob)
	if err != nil {
		return store.UnitBlob{}, err
	}
	u := store.UnitBlob{Facts: facts, Export: export}
	r.units.put(ptr.BlobKey, &u)
	return u, nil
}

// pinnedBlob returns the blob pin's query already resolved pkgHash to, if it
// is still cached.
func (r *Resolver) pinnedBlob(pin exportCachePin, pkgHash uint64) (store.UnitBlob, bool) {
	loaded, _ := pin.blobKeys.Load(pkgHash)
	key, ok := loaded.(uint64)
	if !ok {
		return store.UnitBlob{}, false
	}
	return r.units.get(key)
}

// decodeUnitBlob fetches and decodes blobKey's blob straight from r.cas,
// bypassing r.units' Facts/Export-only cache (see its doc): a caller
// needing a blob's full Index section (ownMethodEntries) cannot go through
// r.units at all, since a cache hit there would silently return an
// Index-less UnitBlob from whatever earlier call first warmed it. pkgHash
// is only used to name the package in an error message.
func (r *Resolver) decodeUnitBlob(ctx context.Context, pkgHash, blobKey uint64) (store.UnitBlob, error) {
	blob, err := r.readBlob(ctx, pkgHash, blobKey)
	if err != nil {
		return store.UnitBlob{}, err
	}
	return store.DecodeUnitBlob(blob)
}

// readBlob returns blobKey's blob from r.cas.
func (r *Resolver) readBlob(ctx context.Context, pkgHash, blobKey uint64) ([]byte, error) {
	blob, ok, err := r.cas.Get(ctx, blobKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("xref: facts blob %x missing from CAS for %s: %w", blobKey, r.pkgPathForHash(pkgHash), store.ErrNotFound)
	}
	return blob, nil
}

// pkgPathForHash returns pkgHash's import path via r.pkgPathByHash, falling
// back to its hex form on the rare miss (a pkgHash unitBlob is asked about
// that names no package in the current snapshot at all), so an error
// message always names something instead of going blank.
func (r *Resolver) pkgPathForHash(pkgHash uint64) string {
	if p, ok := r.pkgPathByHash[pkgHash]; ok {
		return p
	}
	return fmt.Sprintf("pkg#%x", pkgHash)
}

// resolvedSymbol identifies one symbol definition: the defining package's
// hash, its SymbolID hash within that package's facts, its kind, and its
// name.
type resolvedSymbol struct {
	PkgHash uint64
	IDHash  uint64
	Kind    uint8
	Name    string
}

// ErrNoSymbolAt marks resolveAt's "no symbol at this position" family of
// misses -- file not part of any known package, no facts entry for it, or
// its (line, col) matching no reference or definition -- wrapped into the
// returned error rather than left as a bare fmt.Errorf string, so a caller
// (internal/server's handleReferences/handleImplementation) can tell this
// ordinary miss apart from a genuine facts-read failure via errors.Is
// instead of matching message text.
var ErrNoSymbolAt = errors.New("xref: no symbol at this position")

// ErrNotRecorded reports that the facts of the package declaring what is
// referred to have nothing about it, as for a dependency that was not
// indexed.
var ErrNotRecorded = errors.New("xref: target not recorded in its package's facts")

// resolveAt resolves the symbol at (file, line, col): a reference there
// resolves to what it points to; a definition there resolves to itself.
func (r *Resolver) resolveAt(ctx context.Context, file string, line, col uint32) (resolvedSymbol, error) {
	pkgPath, ok := r.pkgPathForFile(file)
	if !ok {
		return resolvedSymbol{}, fmt.Errorf("xref: %s is not part of any known package: %w", file, ErrNoSymbolAt)
	}
	pkgHash := store.Hash(pkgPath)

	u, err := r.unitBlob(ctx, pkgHash)
	if err != nil {
		return resolvedSymbol{}, fmt.Errorf("xref: read facts for %s: %w", pkgPath, err)
	}
	v, err := store.NewView(u.Facts)
	if err != nil {
		return resolvedSymbol{}, err
	}
	fileIdx, ok := r.fileIndexOf(v, file)
	if !ok {
		return resolvedSymbol{}, fmt.Errorf("xref: %s has no entry in %s's facts: %w", file, pkgPath, ErrNoSymbolAt)
	}

	if ref, ok := v.RefsAt(fileIdx, line, col); ok {
		out, err := r.resolveRefTarget(ctx, ref)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				return resolvedSymbol{}, fmt.Errorf("xref: no symbol at %s:%d:%d: %w", file, line, col, ErrNoSymbolAt)
			}
			return resolvedSymbol{}, err
		}
		return out, nil
	}
	if s, ok := symbolAtPosition(v, fileIdx, line, col); ok {
		return resolvedSymbol{PkgHash: pkgHash, IDHash: s.IDHash(), Kind: s.Kind(), Name: s.Name()}, nil
	}
	return resolvedSymbol{}, fmt.Errorf("xref: no symbol at %s:%d:%d: %w", file, line, col, ErrNoSymbolAt)
}

// fieldDefinedAt returns the struct field declared at (file, line, col). It
// matters for an embedded field, whose identifier is also a reference to the
// type, which resolveAt prefers.
func (r *Resolver) fieldDefinedAt(ctx context.Context, file string, line, col uint32) (resolvedSymbol, bool) {
	pkgPath, ok := r.pkgPathForFile(file)
	if !ok {
		return resolvedSymbol{}, false
	}
	pkgHash := store.Hash(pkgPath)
	u, err := r.unitBlob(ctx, pkgHash)
	if err != nil {
		return resolvedSymbol{}, false
	}
	v, err := store.NewView(u.Facts)
	if err != nil {
		return resolvedSymbol{}, false
	}
	fileIdx, ok := r.fileIndexOf(v, file)
	if !ok {
		return resolvedSymbol{}, false
	}
	s, ok := symbolAtPosition(v, fileIdx, line, col)
	if !ok || s.Kind() != index.KindField {
		return resolvedSymbol{}, false
	}
	return resolvedSymbol{PkgHash: pkgHash, IDHash: s.IDHash(), Kind: s.Kind(), Name: s.Name()}, true
}

// resolveRefTarget looks up ref's target symbol's kind and name from its
// defining package's facts. When the defining package itself has no facts
// recorded — always the case for a standard-library or module dependency
// symbol, since the facts index only ever covers root (workspace) packages
// (see New's fileToPkg doc), and occasionally a root package whose own
// facts build has not happened yet — this still returns ref's own
// (PkgHash, IDHash) rather than failing outright: that pair is exactly what
// addRef (internal/index/facts.go) already wrote into the reverse posting
// index for every workspace call site referencing it, over in the source
// package's own facts, regardless of whether the target's defining package
// was ever itself indexed. Kind and Name are left at their zero values in
// this case (Kind's zero, KindFunc, is never index.KindMethod, so
// References' corresponding-method lookup is safely skipped for a target
// whose real kind is unknown here — see References' own doc). A caller
// that specifically needs the target's own name or declaration (Definition)
// still fails for such a target exactly as before, since it must
// call symbolByHash again for (PkgHash, IDHash) to get that.
func (r *Resolver) resolveRefTarget(ctx context.Context, ref store.Ref) (resolvedSymbol, error) {
	name, kind, _, err := r.symbolByHash(ctx, ref.ToPkgHash(), ref.ToSymbolIDHash())
	if err != nil {
		if errors.Is(err, errSymbolNotFound) {
			return resolvedSymbol{PkgHash: ref.ToPkgHash(), IDHash: ref.ToSymbolIDHash()}, nil
		}
		return resolvedSymbol{}, err
	}
	return resolvedSymbol{PkgHash: ref.ToPkgHash(), IDHash: ref.ToSymbolIDHash(), Kind: kind, Name: name}, nil
}

// errSymbolNotFound is symbolByHash's sentinel for an ordinary miss: idHash
// names nothing in pkgHash's current facts, or those facts do not exist at
// all. Every genuine failure symbolByHash can hit ends up as this same
// error, EXCEPT ctx being canceled or timing out, which symbolByHash always
// returns as-is (see its own doc) so a caller can tell the two apart with a
// plain errors.Is check instead of both looking identically like "no such
// candidate".
var errSymbolNotFound = errors.New("xref: symbol not found")

// symbolByHash returns the name, kind, and declaration location recorded for
// idHash in pkgHash's facts blob. It goes through unitBlob (full), not a
// Facts-only read: symbolByHash is shared by implementation.go's
// candidate-confirmation loops, where a symbolByHash call (get a
// candidate's name) is almost always followed moments later by a
// resolveNamed call needing that SAME package's Export (decode it and call
// types.Implements) — a Facts-only read here would cost a partial read now
// and a full read again right after, strictly more bytes than one full
// read up front.
//
// The returned error is always either errSymbolNotFound (see its doc) or,
// when ctx was canceled or timed out during unitBlob's read, ctx's own
// error unwrapped from it: a candidate-resolution loop over many
// symbolByHash calls (implementation.go's implementingTypes and its
// siblings) must check for the latter with errors.Is(err, ctx.Err()) or
// simply propagate any non-errSymbolNotFound error outward, rather than
// `continue`-ing past it the same way it does an ordinary miss — doing so
// would silently turn a query that was actually interrupted partway
// through into what looks like a complete, merely-empty(er) result.
func (r *Resolver) symbolByHash(ctx context.Context, pkgHash, idHash uint64) (name string, kind uint8, loc Location, err error) {
	u, err := r.unitBlob(ctx, pkgHash)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", 0, Location{}, cerr
		}
		return "", 0, Location{}, errSymbolNotFound
	}
	v, err := store.NewView(u.Facts)
	if err != nil {
		return "", 0, Location{}, errSymbolNotFound
	}
	s, found := v.LookupSymbol(idHash)
	if !found {
		return "", 0, Location{}, errSymbolNotFound
	}
	path, err := v.FileAt(int(s.FileIdx()))
	if err != nil {
		return "", 0, Location{}, errSymbolNotFound
	}
	loc = Location{File: absPath(r.root, path, r.relative), Line: s.Line(), Col: s.Col(), EndCol: s.Col() + u32len(len(s.Name()))}
	return s.Name(), s.Kind(), loc, nil
}

// defaultExportCacheBytes bounds exportCache's retained gcexportdata decode
// cache, measured the same way internal/depcheck's exportDecodeCap is (see
// exportCache's doc): a serialized-blob byte sum, not the live
// *types.Package object graph those blobs decode into. Same 256MiB value as
// exportDecodeCap and defaultUnitCacheBytes -- generous enough that one
// query's own candidate closure stays resident for its own duration, while
// still bounding a long Resolver lifetime's unbounded growth (the gap
// r.units already closed for raw blob bytes; r.cache had none until this).
const defaultExportCacheBytes = 256 << 20

// exportCachePin is one top-level query's own snapshot of r's (fset, cache)
// pair (see pinExportCache), so every resolveNamed/resolveMethodFunc call
// that query makes -- directly, or through a confirmation loop visiting
// many candidates -- decodes into the SAME gcexportdata imports map. Two
// decodes into DIFFERENT (fset, cache) pairs build two distinct *types.Named
// for what is, in source, the same shared dependency type two candidates
// both import, which silently fails a types.Implements comparison between
// them -- exportcache_split_test.go reproduces exactly this collapsing a
// genuine 3-implementer result to 1 (or, with a smaller cap, to 0) once
// exportCache's reset fell between two decodes belonging to one query.
type exportCachePin struct {
	fset  *token.FileSet
	cache *typecheck.Cache
	// blobKeys holds the facts blob of each package the query has read, by
	// package hash: a query reads a package's facts once per candidate and
	// method name, and looking its unit up allocates each time.
	blobKeys *sync.Map
}

// exportCachePinKey is the context key pinExportCache/exportCacheFor use.
type exportCachePinKey struct{}

// pinExportCache returns a child of ctx carrying r's current (fset, cache)
// pair for the rest of one top-level query's call chain. Implementation,
// References, Supertypes, and Subtypes each call this exactly once, at
// their own entry, before any resolveNamed/resolveMethodFunc call of their
// own: exportCache's coarse cap reset (see its doc) can then only ever fire
// between two SEPARATE top-level queries, never between two decodes
// belonging to the same one. Idempotent -- a ctx that already carries a pin
// is returned unchanged -- so a caller reached from within an
// already-pinned entrypoint doesn't re-pin against a possibly-since-reset
// generation partway through.
func (r *Resolver) pinExportCache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(exportCachePinKey{}).(exportCachePin); ok {
		return ctx
	}
	fset, cache := r.exportCache()
	return context.WithValue(ctx, exportCachePinKey{}, exportCachePin{fset: fset, cache: cache, blobKeys: new(sync.Map)})
}

// exportCacheFor returns ctx's pinned (fset, cache) pair (see
// pinExportCache), falling back to exportCache's own unpinned check+reset
// for a caller reached without one -- every production call chain pins at
// its own public entrypoint; only this package's own tests calling
// resolveNamed/resolveMethodFunc directly hit the fallback.
func (r *Resolver) exportCacheFor(ctx context.Context) (*token.FileSet, *typecheck.Cache) {
	if pin, ok := ctx.Value(exportCachePinKey{}).(exportCachePin); ok {
		return pin.fset, pin.cache
	}
	return r.exportCache()
}

// exportCache returns r's current (fset, cache) pair, first discarding and
// replacing both together -- coarse, whole-pair reset, never fset alone
// (typecheck.Cache's own doc: "must discard the Cache and its fset
// together, never independently") -- if r.cache's retained blob bytes
// exceed r.exportCacheBytes. Mirrors internal/depcheck's
// exportResolver.resolve, except pinExportCache is the only call site that
// matters in practice: every decode within one query reuses ITS pin rather
// than calling this directly (see pinExportCache's own doc for why that
// distinction is load-bearing, not cosmetic).
func (r *Resolver) exportCache() (*token.FileSet, *typecheck.Cache) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if r.cache.Bytes() > r.exportCacheBytes {
		r.fset = token.NewFileSet()
		r.cache = typecheck.NewCache()
		r.exportCacheResets++
	}
	return r.fset, r.cache
}

// exportCacheResetCount returns the number of times exportCache has
// discarded and replaced r's (fset, cache) pair for crossing
// r.exportCacheBytes, so far. Test-observability hook for asserting the
// byte cap actually evicts (see exportCache's own regression test): once a
// reset has happened, r.cache.Decodes() alone under-reports total decode
// work, since typecheck.NewCache's replacement starts that counter back at
// 0.
func (r *Resolver) exportCacheResetCount() int64 {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	return r.exportCacheResets
}

// confirmRunCount returns the number of times implementingTypesConfirm/
// embeddingInterfacesConfirm/implementedInterfacesConfirm/
// interfacesSatisfiedByMethodByKeyConfirm have actually executed (a memo miss),
// as opposed to being served from implementation.go's own memo wrappers.
// Test-observability hook, mirroring typecheck.Cache.Decodes' role: asserts
// that a repeat Implementation/References query reuses a prior
// confirmation instead of re-running the LookupMethod-plus-fingerprint/
// decode loop that dominates the "resolve" phase on a large workspace.
func (r *Resolver) confirmRunCount() int64 {
	return r.confirmRuns.Load()
}

// resolveNamed decodes pkgPath's export data through ctx's pinned
// (fset, cache) pair (see exportCacheFor) and looks up name in its package
// scope.
func (r *Resolver) resolveNamed(ctx context.Context, pkgPath, name string) (*types.Named, error) {
	if _, ok := unsavedFrom(ctx).unit(store.Hash(pkgPath)); ok {
		return nil, errUnsaved
	}
	u, err := r.unitBlob(ctx, store.Hash(pkgPath))
	if err != nil {
		return nil, fmt.Errorf("xref: read export data for %s: %w", pkgPath, err)
	}
	fset, cache := r.exportCacheFor(ctx)
	tpkg, err := typecheck.ReadExport(u.Export, fset, pkgPath, cache)
	if err != nil {
		r.logDecodeFailureOnce(pkgPath, err)
		return nil, fmt.Errorf("xref: decode export data for %s: %w", pkgPath, err)
	}
	obj := tpkg.Scope().Lookup(name)
	if obj == nil {
		return nil, fmt.Errorf("xref: %s not found in package %s export data", name, pkgPath)
	}
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return nil, fmt.Errorf("xref: %s in package %s is not a type", name, pkgPath)
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return nil, fmt.Errorf("xref: %s in package %s is not a named type", name, pkgPath)
	}
	return named, nil
}

// ownMethodEntries returns every store.MethodSymbolEntry pkgHash's own
// facts recorded for the type/interface identified by typeIDHash -- its own
// declared method set (names plus canonical fingerprints), read directly
// from its defining package's own facts blob (u.Index.Methods) rather than
// the cross-package bucketMethod name index LookupMethod queries. Unlike
// LookupMethod, this needs no method name known in advance and no export
// data at all: a package's own facts cover every type or interface it
// declares, exported or not, and declared in a _test.go file or not (see
// internal/index's checkOnePackage) -- making this the tool for deriving an
// otherwise-undecodable type's full method set for the fingerprint
// machinery implementation.go/typehierarchy.go build on.
//
// This deliberately does not go through r.unitBlob: r.units' cache retains
// only a blob's Facts and Export (see its own doc), so a pkgHash whose blob
// another call already warmed the cache for would otherwise silently come
// back with an empty Index here instead of an error, for the exact same
// bytes a fresh decode would have shown Index populated in.
func (r *Resolver) ownMethodEntries(ctx context.Context, pkgHash, typeIDHash uint64) ([]store.MethodSymbolEntry, error) {
	if u, ok := unsavedFrom(ctx).unit(pkgHash); ok {
		return slices.DeleteFunc(slices.Clone(u.Index.Methods), func(m store.MethodSymbolEntry) bool {
			return m.Entry.TypeSymbolIDHash != typeIDHash
		}), nil
	}
	ptr, err := r.db.GetUnit(ctx, pkgHash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("xref: no facts recorded for %s: %w", r.pkgPathForHash(pkgHash), store.ErrNotFound)
		}
		return nil, err
	}
	if entries, ok := r.methods.get(ptr.BlobKey, typeIDHash); ok {
		return entries, nil
	}
	u, err := r.decodeUnitBlob(ctx, pkgHash, ptr.BlobKey)
	if err != nil {
		return nil, err
	}
	return r.methods.put(ptr.BlobKey, u.Index.Methods)[typeIDHash], nil
}

// SetLogger installs l as r's diagnostic logger for implementation-query
// failures (see implementation.go's implDiag/logImplDiag): an empty
// "Go to Implementation" result is otherwise indistinguishable, from the
// client's point of view, between "genuinely no implementers" and a
// resolution step silently failing along the way (e.g. a candidate or the
// queried interface itself whose export data could not be decoded -- the
// exact symptom a real monorepo report traced to an interface method
// signature referencing a module dependency's type). r logs nowhere until
// this is called (the zero value), so every existing New call site --
// production and this package's own test helpers alike -- keeps its
// current silent behavior unless a caller opts in.
func (r *Resolver) SetLogger(l *log.Logger) {
	r.logger = l
}

// logDecodeFailureOnce logs err via r.logger the first time r observes a
// decode failure for pkgPath, deduping every later occurrence. This
// matters because typecheck.ReadExport caches a decode failure and
// returns the identical error on every later resolveNamed/
// resolveMethodFunc call for the same pkgPath (see its doc) — without
// this, that would turn into one log line per query for a package that
// can never successfully decode, for as long as the session runs.
func (r *Resolver) logDecodeFailureOnce(pkgPath string, err error) {
	if r.logger == nil {
		return
	}
	if _, alreadyLogged := r.decodeFailureLogged.LoadOrStore(pkgPath, struct{}{}); alreadyLogged {
		return
	}
	r.logger.Printf("xref: %s", err)
}

// Invalidate replaces r's shared export-data cache with
// typecheck.Cache.Invalidate(pkgPaths)'s result, so a later
// resolveNamed/resolveMethodFunc call re-decodes fresh export data instead
// of silently reusing a *types.Package decoded before pkgPaths' facts were
// last reindexed.
//
// This matters because r.cache is shared across every query for r's whole
// lifetime (see the Resolver doc), while the underlying CAS blob a given
// pkgPath's facts live in changes independently, via a didSave-triggered
// [internal/index.Reindex] running concurrently with query handling.
// gcexportdata.Read (which resolveNamed/resolveMethodFunc call through
// [typecheck.ReadExport]) returns whatever *types.Package is already in the
// imports map it is given for a path, without even looking at the newly
// read bytes, once that path has been decoded into the map once — so
// without this, a package queried once early in a session would keep
// answering from that first decode forever, regardless of how many times
// it is actually reindexed afterward: the "Go to Implementation alternates
// between working and not" instability this exists to close.
//
// pkgPaths is the set of packages whose export data may have changed —
// Server.reindex, this method's production caller, passes only the hops
// index.Reindex actually reprocessed ([index.Stats.Changed]) — not an
// exhaustive reverse-dependency closure. typecheck.Cache.Invalidate covers
// the rest itself: it also drops every cache entry that refers to one of
// pkgPaths, directly or through another dropped entry, so a caller here need
// not enumerate dependents the way an in-place per-path delete would have
// required.
//
// r.units needs no equivalent treatment here: it is keyed by BlobKey, the
// CAS content address a reindex necessarily changes (see unitCache's doc),
// so a stale entry simply stops being looked up on its own rather than
// needing an explicit drop.
//
// A query already holding r's (fset, cache) pair via pinExportCache is
// unaffected: Invalidate returns a new Cache rather than mutating the one
// that query pinned, so it keeps a consistent view for its own duration
// (see typecheck.Cache.Invalidate's own doc). r.decodeFailureLogged is
// cleared per pkgPaths entry regardless, so a failure that recurs after
// reindexing logs again instead of staying silent from
// logDecodeFailureOnce's earlier dedup.
//
// Also clears every confirmMemo outright, rather than surgically dropping
// only entries touching pkgPaths: unlike r.cache (keyed by exactly the
// package whose decode it holds), a confirmMemo entry's correctness depends
// on every CANDIDATE package the confirmation loop it memoized visited, not
// just the queried interface/type's own package -- implementingTypes has no
// existing reverse index from "packages this entry's confirmation touched"
// back to memo keys to invalidate surgically, and building one solely for
// this would be real added bookkeeping for a case (a didSave reindex) that
// is already far rarer than the queries it protects. A full clear costs at
// most what every affected query would have cost before this memo existed
// (see implementation.go's *Confirm functions), never more.
func (r *Resolver) Invalidate(pkgPaths []string) {
	r.cacheMu.Lock()
	r.cache = r.cache.Invalidate(pkgPaths)
	r.cacheMu.Unlock()
	for _, p := range pkgPaths {
		r.decodeFailureLogged.Delete(p)
	}
	r.implementingTypesMemo.clear()
	r.embeddingInterfacesMemo.clear()
	r.implementedInterfacesMemo.clear()
	r.interfacesSatisfiedByMethodMemo.clear()
}

// pkgPathForFile resolves file to its containing package's import path,
// among schedulable (root, or a root's own external "_test") packages only
// — see New's doc for why a genuine dependency file is deliberately never
// found here. A directory's own external "_test" package file resolves
// directly via r.fileToPkg (see New's isExternalTestOfRoot handling), to
// its own distinct pkgPath rather than the base package's, since the two
// packages' facts live in separate units (see isExternalTestOfRoot).
//
// r.fileToPkg (built from graph.Package.GoFiles) never lists an in-package
// _test.go file at all — internal/graph's loadMode loads without
// packages.Config.Tests, the same gap testFilesInPackage exists to close
// for the facts index itself (see internal/index/testfiles.go) — so a
// position inside one always misses there. This falls back to matching
// file's directory against a known package's Dir, mirroring
// internal/check.GraphSource.PackageForFile's identical fallback and
// internal/server.workspace's dirToPkg.
//
// The directory fallback alone is not enough to trust file: it also matches
// an unrelated ad-hoc file sitting in the same directory, which
// testFilesInPackage does not fold into the base unit's facts. Rather than
// duplicate that package-clause filtering here, this returns the
// directory's candidate pkgPath as-is and lets resolveAt's subsequent
// fileIndexOf lookup against the unit's own facts file table — the source
// of truth for what was actually indexed — reject file if it never made it
// in.
func (r *Resolver) pkgPathForFile(file string) (string, bool) {
	if pkgPath, ok := r.fileToPkg[file]; ok {
		return pkgPath, true
	}
	pkgPath, ok := r.dirToPkg[filepath.Dir(file)]
	return pkgPath, ok
}

// isExternalTestOfRoot reports whether pkg is a workspace directory's
// external "_test"-suffixed test package: pkg.ForTest names a Root package
// sharing pkg's own directory. Mirrors internal/index's and
// internal/server's identically-named predicates (kept as separate copies
// per package, the same way this package's own root-only exclusion already
// mirrors internal/check.GraphSource's).
//
// The directory check excludes the rare intermediate-test-variant case
// documented on graph.Package.ForTest: a ForTest-tagged entry whose real
// files live in a completely different directory is not this directory's
// own test package at all.
func isExternalTestOfRoot(snap *graph.Snapshot, pkg *graph.Package) bool {
	if pkg.ForTest == "" {
		return false
	}
	base, ok := snap.Packages[pkg.ForTest]
	return ok && base.Root && base.Dir == pkg.Dir
}

// fileIndexOf returns the index of file (an absolute path) in v's file
// table, converting it to the same root-relative form the table stores
// first when r.relative is set.
func (r *Resolver) fileIndexOf(v *store.View, file string) (uint32, bool) {
	key := file
	if r.relative {
		key = relPath(r.root, file)
	}
	for i := 0; i < v.FileCount(); i++ {
		f, err := v.FileAt(i)
		if err == nil && (f == key || f == file) { // unsaved facts keep paths absolute
			return uint32(i), true
		}
	}
	return 0, false
}

// symbolAtPosition scans v's symbol table for a definition at (fileIdx,
// line) whose identifier span contains col.
func symbolAtPosition(v *store.View, fileIdx, line, col uint32) (store.Symbol, bool) {
	for i := 0; i < v.SymbolCount(); i++ {
		s, err := v.SymbolAt(i)
		if err != nil {
			continue
		}
		if s.FileIdx() != fileIdx || s.Line() != line {
			continue
		}
		end := s.Col() + u32len(len(s.Name()))
		if col >= s.Col() && col < end {
			return s, true
		}
	}
	return store.Symbol{}, false
}

// u32len returns n — always a len() of a symbol name, a source identifier
// that can never plausibly approach 4 GiB — as a uint32, panicking if n is
// negative or exceeds math.MaxUint32. Hitting the panic would mean facts
// data violates an invariant enforced when it was written (see
// internal/store's own u32len), a programmer error rather than
// recoverable untrusted input.
func u32len(n int) uint32 {
	if n < 0 || n > math.MaxUint32 {
		panic(fmt.Sprintf("xref: length %d out of uint32 range", n))
	}
	return uint32(n)
}

// splitSymbolID splits a SymbolID string (as built by [store.BuildSymbolID])
// back into its package path and objectpath.
func splitSymbolID(sid string) (pkgPath, objPath string, ok bool) {
	i := strings.Index(sid, "#")
	if i < 0 {
		return "", "", false
	}
	return sid[:i], sid[i+1:], true
}
