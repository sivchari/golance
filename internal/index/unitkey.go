package index

import (
	"context"
	"encoding/binary"
	"hash/fnv"
	"sort"
	"sync"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// depExportEntry is one dependency's contribution to a package's
// [computeUnitKey]: its import path and a hash that changes with what the
// package is checked against, for a workspace dependency its current export
// data hash (see [store.UnitPointer].ExportHash's doc for why export hash, not
// content hash or blob key) unless the export data is withheld (see
// [unitKeyRecord.apiHash]).
type depExportEntry struct {
	path       string
	exportHash uint64
}

// factsSchemaVersion is folded into every computeUnitKey call so that
// upgrading facts extraction's UnitBlob-index encoding (see
// store.unitVersion/store.schemaVersion's matching bumps) invalidates every
// existing [store.CAS] entry's key, even for a package whose source content
// has not changed on disk. Without this, computeUnitKey is a pure function
// of on-disk content plus dependency export hashes: an untouched package
// would resolve to the exact same key after an upgrade as before it, and
// casHitOutcome's store.DecodeUnitBlob call would then try to decode a CAS
// blob still written under the OLD encoding (the [CAS] directory is shared
// across worktrees and outlives any single database's schemaVersion-driven
// discard — see store.Open's doc) — this mirrors internal/graph's
// cacheVersion, the same "bump a constant to force everything downstream to
// treat existing on-disk state as absent" pattern applied to CAS keys
// instead of the workspace graph cache. Bump this alongside
// store.unitVersion/store.schemaVersion whenever the facts extraction pass
// or the UnitBlob/index-entry encoding it produces changes.
//
// Bumped to 10 for the SymbolIDs of fields and interface methods reached
// through a defined type: an older blob reused by key would keep naming them
// apart from their declaration.
//
// Bumped to 9 for the fingerprints of signatures mentioning type parameters,
// and every method signature's text: an older blob reused by key would keep
// generic methods unfingerprinted.
//
// Bumped to 8 for the SymbolIDs recorded for methods promoted from other
// packages: the byte layout is the same, but an older blob reused by key would
// keep lacking them.
//
// Bumped to 7 for the UnitBlob's Report section and the Go version in the key.
//
// Bumped to 6 for two changes, each of which had taken 5 on its own branch:
// MethodFingerprint hashes CanonicalSignature instead of types.TypeString,
// which kept parameter names and alias spellings, so an older blob never
// matches an implementation whose parameters are named differently from the
// interface's; and cgo files are indexed rather than skipped, which
// factsRebuildEpoch alone would not tell the CAS about.
//
// Bumped to 4 for addRefs' new [store.PostingEntry] output (see its doc and
// store.unitVersion/store.schemaVersion's matching bumps): an
// already-built package's CAS blob has no Postings section at all, so a
// CAS hit would otherwise repopulate the reverse reference index with
// nothing for that package, and References would silently return zero
// results for any symbol only ever referenced from it — this forces
// exactly one real rebuild per package instead, the same "wrong, not
// merely missing" failure mode every bump here exists to force past.
//
// Bumped to 3 for addDef's own-content change (not a wire-encoding change:
// [store.NameEntry]'s byte layout is untouched, and store.schemaVersion is
// deliberately NOT bumped alongside this — see its own doc's "same byte
// layout" note): addDef now records every definition's name/IDHash pair,
// not just exported ones (see its doc), so an already-built package's CAS
// blob still carries the old, exported-only Names section. Without this
// bump, an unchanged package's computeUnitKey would resolve to the exact
// key it already has a CAS hit for, and workspace/symbol would keep
// silently missing that package's unexported symbols forever — this forces
// exactly one real rebuild per package instead.
//
// This is the CAS key side of a two-constant bump discipline: a change to
// the UnitBlob/index-entry encoding, or to what goes into a key at all,
// bumps factsSchemaVersion here (forcing exactly one real rebuild per
// package, as above); a change to fact-extraction semantics with the same
// byte shape but different contents (e.g. a bug fix in what a pass
// records) instead bumps factsRebuildEpoch in index.go, which invalidates
// through DefaultToolchainFingerprint's whole-database check rather than
// per-package CAS keys — see its own doc for why that split exists.
const factsSchemaVersion uint16 = 10

// computeUnitKey returns the CAS blob key for a package whose own source
// content hashes to ownContentHash and whose direct workspace dependencies'
// current export data hashes are deps.
//
// This is the redesign's correctness core (see plan-feat-v0.1.md): folding
// each dependency's *export* hash — not its content hash, and not its own
// blob key — into the key means:
//
//   - A body-only edit to a dependency (its ContentHash changes, its
//     exported API and so its ExportHash does not) never changes this
//     package's key, so it is never forced through revalidation just
//     because something it depends on was merely re-type-checked. This
//     preserves the existing, tested propagation-cutoff behavior
//     (internal/index's ReindexPackages has always compared export data bytes for
//     exactly this reason; Build now shares the same soundness property for
//     free, closing a gap the pre-redesign Build had against a full
//     rebuild that skipped by content hash alone without considering
//     dependents at all).
//   - An API-changing edit to a dependency (its ExportHash changes) always
//     changes every direct importer's key, forcing it back through
//     revalidation — a CAS hit if this exact (own content, dependency API)
//     combination was already built before (e.g. switching back to a
//     previously-visited branch costs nothing beyond the key comparison
//     itself), or a real re-type-check otherwise.
//
// Workspace (root) dependencies contribute their export hash, which changes
// with any type their API refers to, whichever package declares it, or their
// unit key while their export data is withheld. Each of the others
// contributes a hash of the directories and mutable content in its import
// closure (see localDeps): a new version of a module, or an edit of a module
// replaced by a local directory, changes no file of the packages importing
// it.
func computeUnitKey(ownContentHash uint64, deps []depExportEntry) uint64 {
	sorted := append([]depExportEntry(nil), deps...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].path < sorted[j].path })

	h := fnv.New64a()
	var buf [8]byte
	var vbuf [2]byte
	binary.LittleEndian.PutUint16(vbuf[:], factsSchemaVersion)
	_, _ = h.Write(vbuf[:])
	binary.LittleEndian.PutUint64(buf[:], ownContentHash)
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte{0})
	for _, d := range sorted {
		_, _ = h.Write([]byte(d.path))
		_, _ = h.Write([]byte{0})
		binary.LittleEndian.PutUint64(buf[:], d.exportHash)
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

// hashExport returns a deterministic hash of export data bytes (see
// exportHashOf for what [store.UnitPointer].ExportHash is made of).
func hashExport(export []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(export)
	return h.Sum64()
}

// unitKeyRecord is what [keyTable] tracks per package: just enough of its
// current [store.UnitPointer] for a dependent to fold into its own
// [computeUnitKey] call, without needing to read anything beyond this
// database's small per-root index (see the package doc).
type unitKeyRecord struct {
	blobKey    uint64
	exportHash uint64
}

// withheldExport is the export hash of a package whose export data was not
// written (see writeAndValidateExport); written export data is never empty.
var withheldExport = store.NoExportHash

// apiHash returns what the package of rec contributes to its importers' unit
// keys.
//
// With the export data withheld the export hash is the same whatever the
// package declares, and importers are checked against its source, so its own
// unit key stands for it: that changes with its content and with what its
// dependencies export.
func (rec unitKeyRecord) apiHash() uint64 {
	if rec.exportHash == withheldExport {
		return rec.blobKey
	}
	return rec.exportHash
}

// keyTable resolves each root package's current unitKeyRecord, memoizing
// lookups across one Build, ReindexPackages, or CompareStale run: a package processed
// earlier in this same (topologically-ordered) run has its freshly computed
// record available via set; a package this run never touches at all falls
// back to whatever db already has recorded for it, since dependency-order
// processing guarantees any record this run needs has already stabilized —
// either updated moments ago by this same run, or, for a package left
// entirely untouched, unaffected and so still exactly what db already says.
//
// A package this run DID attempt but could not resolve is neither of those:
// fail records that explicitly, and get must never fall back to db for it —
// db's entry, if any, is whatever an earlier, successful run left behind,
// stale with respect to whatever made this run's attempt fail. Folding that
// stale ExportHash into a dependent's computeUnitKey would persist a
// combined key mixing this run's state (the dependent's own content) with a
// previous run's state (the failed dependency's export) as one seemingly
// coherent snapshot — the invariant this type exists to uphold is that a
// persisted unit key never mixes current and stale dependency state.
type keyTable struct {
	ctx    context.Context
	db     *store.DB
	mu     sync.Mutex
	m      map[string]unitKeyRecord
	failed map[string]error
	local  localDeps // the run's dependencies that have no unitKeyRecord
	// refresh collects the file stats found out of date; nil if the run
	// records none.
	refresh *StatRefresh

	versions analysis.ModuleVersions
}

// goVersion returns the language version pkg is type-checked with, the one its
// module declares.
func (t *keyTable) goVersion(pkg *graph.Package) string {
	return typecheck.LangVersion(t.versions.GoVersion(pkg.Dir))
}

// versionEntry is the contribution of pkg's language version to its unit key:
// it decides which features are errors, and no file of the package changes
// with it.
func (t *keyTable) versionEntry(pkg *graph.Package) depExportEntry {
	// Not an import path, so it cannot be taken for a dependency's.
	return depExportEntry{path: "go version", exportHash: stringHash(t.goVersion(pkg))}
}

// newKeyTable returns a keyTable for one Build, ReindexPackages, or CompareStale run,
// checked against ctx (that run's own context) on every db read (see get).
func newKeyTable(ctx context.Context, db *store.DB) *keyTable {
	return &keyTable{ctx: ctx, db: db, m: make(map[string]unitKeyRecord)}
}

func (t *keyTable) set(path string, rec unitKeyRecord) {
	t.mu.Lock()
	t.m[path] = rec
	t.mu.Unlock()
}

// fail records that path was attempted this run but could not be resolved:
// a later get(path) must report ok=false instead of silently falling back
// to db's possibly-stale record for it (see the type doc's invariant). The
// caller that would otherwise have called set on success calls fail on any
// error instead — path is never both set and failed in the same run.
func (t *keyTable) fail(path string, err error) {
	t.mu.Lock()
	if t.failed == nil {
		t.failed = make(map[string]error)
	}
	t.failed[path] = err
	t.mu.Unlock()
}

// failure returns the error fail recorded for path this run, or nil if get
// has no reason to report path unresolvable — for a caller building a
// diagnostic that names why a dependency could not be resolved, rather than
// just that it could not.
func (t *keyTable) failure(path string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed[path]
}

// get returns path's current unitKeyRecord. ok is false when path has never
// been indexed at all (no [store.UnitPointer] recorded and nothing computed
// for it yet this run) — e.g. a dependency that itself has no Go files,
// which is never scheduled as a job of its own (see internal/index's
// Build/ReindexPackages; the caller filters these out before ever calling get for
// them) — or when path was attempted this run and fail recorded it as
// unresolved (see failure and the type doc's invariant). In the latter case
// db is never consulted, even if it holds an older, otherwise-valid-looking
// record for path.
func (t *keyTable) get(path string) (unitKeyRecord, bool) {
	t.mu.Lock()
	rec, ok := t.m[path]
	if ok {
		t.mu.Unlock()
		return rec, true
	}
	_, didFail := t.failed[path]
	t.mu.Unlock()
	if didFail {
		return unitKeyRecord{}, false
	}
	p, err := t.db.GetUnit(t.ctx, store.Hash(path))
	if err != nil {
		return unitKeyRecord{}, false
	}
	rec = unitKeyRecord{blobKey: p.BlobKey, exportHash: p.ExportHash}
	t.set(path, rec)
	return rec, true
}
