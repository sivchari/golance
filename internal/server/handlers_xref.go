package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// resolverOrWarn returns the current facts-index Resolver, or ok=false if
// there is none now. On the first such call it logs the reason to the client
// once via window/logMessage (not showMessage: the index building is routine,
// not a failure, and some clients render showMessage as a blocking modal — see
// logMessage's doc); later calls stay silent so a burst of queries during
// index build does not spam the log. It suits an answer that does without the
// index meanwhile; one that cannot asks awaitResolver.
//
// It first waits for an existing index being opened, giving up, with
// ok=false, once ctx is done.
func (s *Server) resolverOrWarn(ctx context.Context) (*xref.Resolver, bool) {
	if s.warmOpen.wait(ctx) != nil {
		return nil, false
	}
	idx := s.idx.Load()
	if idx == nil {
		if s.indexBuildingWarned.CompareAndSwap(false, true) {
			s.logMessage("golance: the workspace index is still building; cross-reference queries wait until it completes")
		}
		return nil, false
	}
	return idx.resolver, true
}

// indexUnavailableError is the LSP error references/implementation/
// workspaceSymbol/rename answer with when there is no index and none to wait
// for, instead of an ordinary empty result: an automated client (e.g. an AI
// coding agent) cannot otherwise tell "0 matches for want of an index" apart
// from a genuine "0 matches, this symbol is really unused". A build under way
// is not such a case: those requests wait for it (awaitIndex).
//
// The message itself distinguishes a build that failed (s.indexFailedWarned —
// set only when a build attempt finished leaving no index open at all, see
// warnIndexUnavailable's callers) or ended without an index from one not yet
// finished: claiming "still building" of the former would mislead a caller
// into thinking a retry will eventually succeed on its own. feature names the
// specific request kind (e.g. "references") for the message.
//
// A failed initial workspace load (s.wsLoadErr, see failWorkspaceLoad) takes
// precedence over both: no index build is even attempted without a loaded
// import graph, so "still building" would be false and a retry of the same
// request cannot succeed until the user fixes the cause (e.g. an untidy
// go.mod) — which the message reports verbatim.
//
// A request whose ctx is done gets ctx's error instead: it may have found no
// resolver only for having stopped waiting.
func (s *Server) indexUnavailableError(ctx context.Context, feature string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e := s.wsLoadErr.Load(); e != nil {
		return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), fmt.Sprintf("golance: the workspace failed to load (%v); %s is unavailable until it loads", e.err, feature))
	}
	if s.indexFailedWarned.Load() {
		return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), fmt.Sprintf("golance: the workspace index failed to build; %s is unavailable until the next successful build", feature))
	}
	if s.indexGivenUp.Load() {
		return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), fmt.Sprintf("golance: the workspace has no index; %s is unavailable until the next successful build", feature))
	}
	return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), fmt.Sprintf("golance: the workspace index is still building; %s is unavailable until it completes", feature))
}

// xrefPosition converts an LSP Position for path's current editor buffer
// into the 1-based line/byte-column coordinates internal/xref queries
// take, correcting for any unsaved edits (see dirty.go) since xref answers
// from the on-disk facts index.
//
// ok is also false, silently, when pos falls outside text's current bounds
// (positionToXref): a narrow race between the client's query and a
// just-applied edit shrinking the file, which the client's very next
// request already answers against the up-to-date buffer -- logging that
// would be noise for something that is never actionable. An overlay read
// failure is a different matter (see below) and is logged.
func (s *Server) xrefPosition(path string, pos protocol.Position) (line, col int, ok bool) {
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		s.logger.Printf("server: xref position for %s: %v", path, err)
		return 0, 0, false
	}
	offset, ok := byteOffsetForPosition(text, pos)
	if !ok {
		return 0, 0, false
	}
	l, c := lineColForByteOffset(text, ontoWord(text, offset))
	return int(s.correctQueryLine(path, l)), int(c), true
}

// xrefCancelCheckInterval bounds how often toLSPLocations checks ctx.Err()
// while converting one file's locations: often enough that a canceled
// request stops promptly, rarely enough that the check itself is not the
// cost.
const xrefCancelCheckInterval = 1024

// xrefConcurrencyLimit bounds how many files toLSPLocations/foldIncomingCalls
// convert concurrently: enough parallelism to amortize a references result
// spread across thousands of files, without spawning more goroutines than
// this machine has cores to run them on.
func xrefConcurrencyLimit() int {
	if n := runtime.NumCPU(); n < 8 {
		return n
	}
	return 8
}

// toLSPLocations converts xref Locations to LSP Locations, applying dirty
// correction per result file and dropping any that cannot be resolved.
// Locations are grouped by file and each file's group converted in its own
// goroutine (bounded by xrefConcurrencyLimit), since a large references
// result can span thousands of distinct files on a big monorepo; each
// file's own xrefFileEntry (read and dirty-corrected once, see its doc) is
// built and used by exactly one goroutine, so no cache map is ever mutated
// concurrently. Results are written into a slice pre-sized by locs' own
// index and reassembled in that same order afterward, so the returned
// slice matches locs' original order regardless of which file's goroutine
// finished first.
//
// ctx is checked at the start of each file's conversion and every
// xrefCancelCheckInterval locations within it; a canceled conversion
// returns nil rather than running to completion, since the caller's
// existing empty-result handling already covers nil and an LSP client that
// gives up on a slow request and retries (as golance's own editor client
// does) would otherwise stack another full conversion on top of the one
// still running for no benefit.
func (s *Server) toLSPLocations(ctx context.Context, locs []xref.Location) protocol.LocationSlice {
	byFile := make(map[string][]int, len(locs))
	for i, loc := range locs {
		byFile[loc.File] = append(byFile[loc.File], i)
	}

	results := make(protocol.LocationSlice, len(locs))
	resolved := make([]bool, len(locs))

	var wg sync.WaitGroup
	var canceled atomic.Bool
	slots := make(chan struct{}, xrefConcurrencyLimit())
	for file, idxs := range byFile {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if s.toLSPLocationsForFile(ctx, file, idxs, locs, results, resolved) != nil {
				canceled.Store(true)
			}
		})
	}
	wg.Wait()
	if canceled.Load() {
		return nil
	}

	out := make(protocol.LocationSlice, 0, len(locs))
	for i, ok := range resolved {
		if ok {
			out = append(out, results[i])
		}
	}
	return out
}

// toLSPLocationsForFile converts file's own locations (locs[i] for i in
// idxs), writing each successfully-resolved one into results[i]/resolved[i]
// -- toLSPLocations' own pre-sized, index-addressed output, safe to write
// from multiple concurrent goroutines since idxs across different files'
// calls never overlap. Returns ctx's own error the moment it is observed,
// letting toLSPLocations tell a canceled conversion from a complete one.
func (s *Server) toLSPLocationsForFile(ctx context.Context, file string, idxs []int, locs []xref.Location, results protocol.LocationSlice, resolved []bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cache := make(map[string]*xrefFileEntry, 1)
	e := s.xrefFileEntryFor(file, cache)
	if e == nil {
		return nil
	}
	// Once per file: a common symbol has thousands of locations.
	fileURI := uri.File(file)
	for n, idx := range idxs {
		if n%xrefCancelCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		loc := locs[idx]
		rng, ok := e.rangeFor(loc.Line, loc.Col, loc.EndCol)
		if !ok {
			continue
		}
		results[idx] = protocol.Location{URI: fileURI, Range: rng}
		resolved[idx] = true
	}
	return nil
}

func (s *Server) correctResultLocation(loc xref.Location) (protocol.Location, bool) {
	rng, ok := s.correctResultRange(loc.File, loc.Line, loc.Col, loc.EndCol)
	if !ok {
		return protocol.Location{}, false
	}
	return protocol.Location{URI: uri.File(loc.File), Range: rng}, true
}

func (s *Server) handleDefinition(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.DefinitionParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if locs := s.knownDefinition(ctx, p.TextDocument.URI, p.Position); len(locs) > 0 {
		return locs, nil
	}
	return s.searchDefinition(ctx, &p)
}

// searchDefinition is handleDefinition for what the last check of the package
// does not tell.
func (s *Server) searchDefinition(ctx context.Context, p *protocol.DefinitionParams) (any, error) {
	// The index is built from what is saved, and a position in anything else
	// is only roughly mapped onto it: there the types of the content held
	// answer first, and the index what they leave open.
	if _, _, unsaved := s.dirtyLines(p.TextDocument.URI.FsPath()); unsaved {
		if locs := s.definitionFallback(ctx, p.TextDocument.URI, p.Position); len(locs) > 0 {
			return locs, nil
		}
	}
	var (
		resolver *xref.Resolver
		ok       bool
		fallback protocol.LocationSlice
	)
	if err := s.untilKnown(ctx, func() (unknown bool) {
		if resolver, ok = s.resolverOrWarn(ctx); ok {
			return false
		}
		fallback = s.definitionFallback(ctx, p.TextDocument.URI, p.Position)
		return len(fallback) == 0 && s.onIdentifier(ctx, p.TextDocument.URI, p.Position)
	}); err != nil {
		return nil, err
	}
	if !ok {
		// The fallback needs a loaded workspace; with none because the load
		// failed, an empty result would read as "no definition here" rather
		// than "golance is broken until go.mod is fixed".
		if len(fallback) == 0 && s.wsLoadErr.Load() != nil {
			return nil, s.indexUnavailableError(ctx, "definition")
		}
		return fallback, nil
	}
	path := p.TextDocument.URI.FsPath()
	line, col, ok := s.xrefPosition(path, p.Position)
	if !ok {
		return protocol.LocationSlice(nil), nil
	}
	phaseTimerFrom(ctx).enter("facts.Definition")
	locs, err := resolver.Definition(ctx, path, line, col)
	if err != nil {
		// Most errors here mean "no symbol at this position" — a routine
		// outcome the LSP client already handles as an empty result, not
		// something to surface as a protocol error. Log it so a genuine
		// facts-read failure is still visible, rather than silently
		// indistinguishable from an ordinary miss.
		locs := s.definitionFallback(ctx, p.TextDocument.URI, p.Position)
		// An index that records nothing about the target is no failure when
		// the fallback answers.
		if !errors.Is(err, xref.ErrNotRecorded) || len(locs) == 0 {
			s.logger.Printf("server: definition at %s:%d:%d: %v", path, line, col, err)
		}
		return locs, nil
	}
	if len(locs) == 0 {
		// The facts index only ever covers root (workspace) packages (see
		// internal/index/scheduler.go's doc) and can otherwise legitimately
		// have no entry for a resolvable position; fall through to the
		// same type-info-based path used when the index cannot be
		// consulted at all, rather than treating an empty index answer as
		// final.
		return s.definitionFallback(ctx, p.TextDocument.URI, p.Position), nil
	}
	return s.toLSPLocations(ctx, locs), nil
}

// definitionFallback answers handleDefinition from the types of the file
// asked about (see identifierInFile), which needs no index: for content that
// is not saved, and for whenever the workspace facts index cannot answer: it
// has not finished building yet (resolverOrWarn's ok=false), a store query
// against it failed, or it legitimately has no entry for this position. A package-QUALIFIER
// identifier (the "os" in "os.Getenv") resolves via
// langfeat.PackageNameDefinition to its import spec, tried before
// SamePackageDefinition since a *types.PkgName's Pkg() reports the
// importing package and would otherwise be mistaken for one (see
// PackageNameDefinition's doc). An identifier declared in cp's own package
// resolves via langfeat.SamePackageDefinition, exact down to the column,
// needing no index at all; a standard library or module dependency
// identifier resolves through dependencyDefinition's depcheck.Provider path
// instead, exact to the column as well (see internal/depcheck's package
// doc), as does one of another workspace package the index does not record.
func (s *Server) definitionFallback(ctx context.Context, u uri.URI, pos protocol.Position) protocol.LocationSlice {
	cf := s.identifierInFile(ctx, u, pos)
	if !cf.ok {
		return nil
	}
	return s.definitionFrom(ctx, cf, unmoved, s.dependencyDefinition)
}

// knownDefinition answers definition from the types of the last check of the
// package where a check of the content held would answer the same (see
// check.Engine.Earlier), nil otherwise: nothing is checked, and for a target
// in the package the index is not read either.
func (s *Server) knownDefinition(ctx context.Context, u uri.URI, pos protocol.Position) protocol.LocationSlice {
	ws := s.workspace()
	if ws == nil {
		return nil
	}
	path := u.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil
	}
	offset, ok := byteOffsetForPosition(text, pos)
	if !ok {
		return nil
	}
	phaseTimerFrom(ctx).enter("check.Earlier")
	earlier, ok := ws.engine.Earlier(path, text, ontoWord(text, offset))
	if !ok {
		return nil
	}
	was, ok := earlier.Package.FileText(path)
	if !ok {
		return nil
	}
	cf := checkedFileResult{cp: earlier.Package, path: path, text: was, offset: earlier.Offset, ok: true}
	locs := s.definitionFrom(ctx, cf, earlier.CurrentRange, s.recordedDefinition)
	if len(locs) > 0 {
		ws.engine.CountAnswer("definition", path, check.AnsweredByEarlierCheck)
	}
	return locs
}

// currentRange returns where the content held has the bytes [start, end) a
// check saw in path, if it still does.
type currentRange func(path string, start, end int) (from, to int, ok bool)

// unmoved is the currentRange of a check of the content held.
func unmoved(_ string, start, end int) (from, to int, ok bool) { return start, end, true }

// outsideDefinition finds the declaration of what cf is on in another package.
type outsideDefinition func(ctx context.Context, cf checkedFileResult) (xref.Location, bool)

// recordedDefinition is dependencyDefinition for an answer that waits for
// nothing: an index not open yet is left to searchDefinition to wait for, and
// a package of the workspace is not read from source, as what the index does
// not record of one it may still answer from its own reading of the position.
func (s *Server) recordedDefinition(ctx context.Context, cf checkedFileResult) (xref.Location, bool) {
	ws := s.workspace()
	if ws == nil {
		return xref.Location{}, false
	}
	root := false
	if pkgPath, _, ok := langfeat.DependencyDefinitionTarget(cf.cp, cf.path, cf.offset); ok {
		pkg, found := ws.snap.Package(pkgPath)
		root = found && pkg.Root
	}
	switch open := s.idx.Load() != nil; {
	case root && open:
		return s.factsIndexDeclaration(ctx, cf)
	case root:
		return xref.Location{}, false
	case open:
		return s.dependencyDefinition(ctx, cf)
	}
	return s.sourceDefinition(ctx, cf)
}

// definitionFrom answers definition about cf from the types of cf.cp.
func (s *Server) definitionFrom(ctx context.Context, cf checkedFileResult, current currentRange, outside outsideDefinition) protocol.LocationSlice {
	if loc, ok := s.importDefinition(cf); ok {
		return s.toLSPLocations(ctx, []xref.Location{loc})
	}
	if loc, ok := s.builtinDefinition(cf); ok {
		return s.toLSPLocations(ctx, []xref.Location{loc})
	}
	if info, err := langfeat.PackageNameDefinition(cf.cp, cf.path, cf.offset); err != nil {
		s.logger.Printf("server: package name definition %s: %v", cf.path, err)
	} else if info != nil {
		return s.samePackageDefinitionLocation(info, current)
	}
	info, err := langfeat.SamePackageDefinition(cf.cp, cf.path, cf.offset)
	if err != nil {
		s.logger.Printf("server: same-package definition %s: %v", cf.path, err)
	} else if info != nil {
		return s.samePackageDefinitionLocation(info, current)
	}
	if loc, ok := outside(ctx, cf); ok {
		return s.toLSPLocations(ctx, []xref.Location{loc})
	}
	return nil
}

// samePackageDefinitionLocation converts a SamePackageDefInfo (byte offsets
// against info.File's own current buffer) into an LSP location, the same
// pattern typeDefinitionSameFile uses for langfeat.TypeDefInfo.
func (s *Server) samePackageDefinitionLocation(info *langfeat.SamePackageDefInfo, current currentRange) protocol.LocationSlice {
	text, err := s.overlay.ReadFile(info.File)
	if err != nil {
		s.logger.Printf("server: same-package definition read %s: %v", info.File, err)
		return nil
	}
	start, end, ok := current(info.File, info.Range.StartOffset, info.Range.EndOffset)
	if !ok {
		return nil
	}
	rng, ok := offsetRangeToLSP(text, start, end)
	if !ok {
		return nil
	}
	return protocol.LocationSlice{{URI: uri.File(info.File), Range: rng}}
}

// builtinDefinition is definitionFallback's path for a universe
// (predeclared) identifier or the error interface's Error method — Pkg()
// == nil, unambiguous from the identifier's own resolved types.Object, so
// this runs before SamePackageDefinition/dependencyDefinition's own
// (redundant, since both decline Pkg() == nil already) resolution attempt
// — resolved into the toolchain's $GOROOT/src/builtin/builtin.go, gopls's
// own resolution target for these same identifiers (see
// langfeat.BuiltinDefinition's doc).
func (s *Server) builtinDefinition(cf checkedFileResult) (xref.Location, bool) {
	info, err := langfeat.BuiltinDefinition(cf.cp, cf.path, cf.offset)
	if err != nil {
		s.logger.Printf("server: builtin definition %s: %v", cf.path, err)
		return xref.Location{}, false
	}
	if info == nil {
		return xref.Location{}, false
	}
	return builtinDefLocation(s.logger, info)
}

// builtinDefLocation converts a BuiltinDefInfo -- builtinDefinition's own
// (langfeat.BuiltinDefinition) or handleTypeDefinition's (a predeclared
// named type's TypeDefInfo.Builtin, langfeat.TypeDefinitions) -- into an
// xref.Location. ok is false if builtin.go no longer exists on disk (a
// relocated or removed toolchain install between resolution and this
// call, logged since every predeclared identifier's hover/definition/
// typeDefinition silently degrades for the rest of the process once this
// starts happening — see loadBuiltinFileOnce's own process-lifetime cache)
// or any coordinate overflows uint32, the same bounds check every other
// xref.Location construction in this package applies.
func builtinDefLocation(logger *log.Logger, info *langfeat.BuiltinDefInfo) (xref.Location, bool) {
	if _, err := os.Stat(info.Filename); err != nil {
		logger.Printf("server: builtin definition: declaration source %s: %v", info.Filename, err)
		return xref.Location{}, false
	}
	if info.Line <= 0 || int64(info.Line) > math.MaxUint32 ||
		info.Col <= 0 || int64(info.Col) > math.MaxUint32 ||
		info.EndCol <= 0 || int64(info.EndCol) > math.MaxUint32 {
		return xref.Location{}, false
	}
	return xref.Location{File: info.Filename, Line: uint32(info.Line), Col: uint32(info.Col), EndCol: uint32(info.EndCol)}, true
}

// dependencyDefinition is definitionFallback's path for a symbol not
// declared in cf's own package and not yet (or not ever) answerable from
// the workspace facts index: the standard library, a module dependency, or
// another workspace (root) package while the facts index is still building
// or legitimately has no entry for this position (see
// internal/index/scheduler.go's doc — an individual package can end up with
// none). This resolves it instead through the type-checked package's own
// Uses/Defs, mapped into a source-type-checked copy of the target package
// via ws.depProvider (internal/depcheck) — exact to the column, and able to
// see unexported types (see internal/langfeat.DependencyDefinition,
// internal/depcheck's package doc) — rather than the line-only,
// exported-only positions gcexportdata/depCache offer.
//
// A root-package target used to be excluded here entirely, to avoid a
// stale-data race TestE2E_WorktreeSharesIndex once pinned: a save landing
// while the facts index was still unavailable used to be silently dropped,
// with no retry once the index later opened, so an early answer risked
// masking that loss. handleDidSave's markDirty/drainDirty (documentsync.go)
// closed that gap — a save made during the index-build window is always
// reindexed once the index opens, whether or not this path already
// answered a query for it — so the exclusion no longer protects against
// anything, and cost every cross-package "go to definition" the whole
// cold-start index build's duration (minutes, on a large workspace) for no
// benefit: a healthy facts index still always wins once built, since
// handleDefinition consults it before ever reaching this fallback.
//
// Before falling all the way to depcheck.Decl's source-check, this first
// tries resolving the same target through the on-disk facts index (an O(1)
// DB read) via facts-index-declaration below: the identical fast path
// typeDefinitionCrossPackage already takes for textDocument/typeDefinition.
// This matters most for a ROOT package target the facts index actually has
// an entry for but resolveAt's own reverse-postings lookup missed (a stale
// or as-yet-unindexed reference) — depcheck.Decl would otherwise
// source-type-check that whole root package from scratch just to answer a
// query the index could resolve in a DB read, the dominant cost behind a
// slow "go to definition" on a large workspace.
func (s *Server) dependencyDefinition(ctx context.Context, cf checkedFileResult) (xref.Location, bool) {
	if loc, ok := s.factsIndexDeclaration(ctx, cf); ok {
		return loc, true
	}
	return s.sourceDefinition(ctx, cf)
}

// sourceDefinition is dependencyDefinition by the declaration's source, which
// needs no facts of it: the position export data records where that does, and
// a check of the package from source otherwise.
func (s *Server) sourceDefinition(ctx context.Context, cf checkedFileResult) (xref.Location, bool) {
	ws := s.workspace()
	if ws == nil {
		return xref.Location{}, false
	}
	if loc, ok := s.exportDataDefinition(ws, cf); ok {
		return loc, true
	}
	phaseTimerFrom(ctx).enter("depcheck.Decl")
	info, err := langfeat.DependencyDefinition(ctx, cf.cp, ws.depProvider, cf.path, cf.offset)
	if err != nil {
		s.logger.Printf("server: dependency definition %s: %v", cf.path, err)
		return xref.Location{}, false
	}
	if info == nil {
		return xref.Location{}, false
	}
	if _, err := os.Stat(info.Filename); err != nil {
		s.logger.Printf("server: dependency definition %s: declaration source %s: %v", cf.path, info.Filename, err)
		return xref.Location{}, false
	}
	return declarationLocation(info)
}

// exportDataDefinition is sourceDefinition answered without a check of the
// package from source (see langfeat.RecordedDependencyDefinition). The check
// still runs, behind the answer, for the requests about the symbol that tend to
// follow, such as hover for its doc comment.
func (s *Server) exportDataDefinition(ws *workspace, cf checkedFileResult) (xref.Location, bool) {
	// Before an index is open, reaching for the importer may wait for it.
	if s.idx.Load() == nil {
		return xref.Location{}, false
	}
	info, ok := langfeat.RecordedDependencyDefinition(cf.cp, cf.path, cf.offset)
	if !ok {
		return xref.Location{}, false
	}
	// What is recorded of a package of the workspace may lag behind its files.
	if pkg, found := ws.snap.Package(info.PkgPath); !found || pkg.Root {
		return xref.Location{}, false
	}
	loc, ok := declarationLocation(info)
	if !ok {
		return xref.Location{}, false
	}
	// A failure is that of the request that needs the package to report.
	s.spawn(func(ctx context.Context) { _, _ = ws.depProvider.Package(ctx, info.PkgPath) })
	return loc, true
}

// declarationLocation is info as a location, if its numbers fit one.
func declarationLocation(info *langfeat.DependencyDefinitionInfo) (xref.Location, bool) {
	if info.Line <= 0 || int64(info.Line) > math.MaxUint32 ||
		info.Col <= 0 || int64(info.Col) > math.MaxUint32 ||
		info.EndCol <= 0 || int64(info.EndCol) > math.MaxUint32 {
		return xref.Location{}, false
	}
	return xref.Location{File: info.Filename, Line: uint32(info.Line), Col: uint32(info.Col), EndCol: uint32(info.EndCol)}, true
}

// factsIndexDeclaration is dependencyDefinition's fast pre-check: it
// resolves cf's cursor identifier to (package path, objectpath) via
// langfeat.DependencyDefinitionTarget — the same identity computation
// internal/index's facts extraction uses — and looks that up directly in
// the on-disk facts index via Resolver.TypeDeclaration, an O(1) DB read.
// ok is false whenever that lookup cannot answer (the resolver is not yet
// available, the identifier is not a dependency reference, or the target's
// package has no facts recorded), leaving dependencyDefinition to fall back
// to depcheck.Decl exactly as before.
func (s *Server) factsIndexDeclaration(ctx context.Context, cf checkedFileResult) (xref.Location, bool) {
	resolver, ok := s.resolverOrWarn(ctx)
	if !ok {
		return xref.Location{}, false
	}
	pkgPath, objPath, ok := langfeat.DependencyDefinitionTarget(cf.cp, cf.path, cf.offset)
	if !ok {
		return xref.Location{}, false
	}
	phaseTimerFrom(ctx).enter("facts.Decl")
	return resolver.TypeDeclaration(ctx, pkgPath, objPath)
}

// importDefinition is definitionFallback's path for the cursor being inside
// an import spec's path string (e.g. the quoted "encoding/json"): facts
// extraction never indexes an *ast.ImportSpec (see
// langfeat.ImportPathDefinition's doc), and neither SamePackageDefinition
// nor DependencyDefinition finds an *ast.Ident there to resolve, so without
// this the query answers nothing at all -- the gap this exists to close.
//
// Per gopls, "Go to Definition" on an import path jumps into the imported
// package. internal/graph's Snapshot already has every package in the
// workspace's transitive import graph -- root, module dependency, AND
// standard library alike, since internal/graph's loadMode requests
// NeedFiles for the whole closure, not just root packages -- with real,
// on-disk Go files, so (unlike documentLinkTarget in handlers_nav.go, which
// substitutes a pkg.go.dev URL for anything outside the workspace)
// resolving an import path here never needs that same distinction: any
// package the graph loaded degrades only when it has no Go files
// (unsafe/builtin, or a load failure), not by origin.
//
// gopls itself returns one location per file of the resolved package (see
// golang.org/x/tools/gopls's importDefinition); this instead points at just
// the package's first Go file's package-clause identifier -- the same
// single-file simplification handlers_codeaction.go's packageNameOf
// already makes for the identical "read a package's own declared name"
// need. A definition result needs one always-present, unambiguous
// location, and this still lands the cursor inside the target package,
// without a query-time parse of every one of its files for marginal
// benefit.
func (s *Server) importDefinition(cf checkedFileResult) (xref.Location, bool) {
	pkgPath, ok := langfeat.ImportPathDefinition(cf.cp, cf.path, cf.offset)
	if !ok {
		return xref.Location{}, false
	}
	ws := s.workspace()
	if ws == nil {
		return xref.Location{}, false
	}
	pkg, ok := ws.snap.Package(pkgPath)
	if !ok || len(pkg.GoFiles) == 0 {
		return xref.Location{}, false
	}
	return packageClauseLocation(pkg.GoFiles[0])
}

// packageClauseLocation parses file's package clause fresh from disk (like
// packageNameOf in handlers_codeaction.go) and returns a Location for its
// package name identifier -- e.g. the "io" in "package io" -- rather than
// the bare "package" keyword, consistent with every other Location this
// package returns pointing at a name span, not a keyword.
func packageClauseLocation(file string) (xref.Location, bool) {
	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, file, nil, parser.PackageClauseOnly)
	if err != nil || astFile.Name == nil {
		return xref.Location{}, false
	}
	start := fset.Position(astFile.Name.Pos())
	end := fset.Position(astFile.Name.End())
	if start.Line <= 0 || int64(start.Line) > math.MaxUint32 ||
		start.Column <= 0 || int64(start.Column) > math.MaxUint32 ||
		end.Column <= 0 || int64(end.Column) > math.MaxUint32 {
		return xref.Location{}, false
	}
	return xref.Location{
		File:   file,
		Line:   uint32(start.Line),
		Col:    uint32(start.Column),
		EndCol: uint32(end.Column),
	}, true
}

// handleReferences answers textDocument/references. resolver.References'
// error is split three ways: context.Canceled/DeadlineExceeded propagates
// as-is (rpc's dispatchRequest already maps it to a requestCancelled
// response, and there is nothing useful to fall back to for a request the
// client itself gave up on); xref.ErrNoSymbolAt -- an ordinary "no symbol
// at this position" miss -- keeps the pre-existing fallback-then-empty
// behavior below, since a package-qualifier identifier is exactly such a
// miss (the facts index never records a *types.PkgName as an indexable
// symbol, see packageNameReferencesFallback's doc); any other error is a
// genuine facts-read failure and is logged and surfaced to the client as an
// InternalError instead of silently answering an empty result, which used
// to make a real fault indistinguishable from a true "0 references" answer.
func (s *Server) handleReferences(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.ReferenceParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if locs, ok := s.coldReferences(ctx, p.TextDocument.URI, p.Position, p.Context.IncludeDeclaration); ok {
		return s.toLSPLocations(ctx, locs), nil
	}
	resolver, ok := s.repairedResolver(ctx)
	if !ok {
		if locs, ok := s.packageNameReferencesFallback(ctx, p.TextDocument.URI, p.Position, p.Context.IncludeDeclaration); ok {
			return locs, nil
		}
		return nil, s.indexUnavailableError(ctx, "references")
	}
	path := p.TextDocument.URI.FsPath()
	if locs, ok := s.excludedReferences(ctx, path, p.Position, p.Context.IncludeDeclaration); ok {
		return s.toLSPLocations(ctx, locs), nil
	}
	line, col, ok := s.xrefPosition(path, p.Position)
	if !ok {
		return protocol.LocationSlice(nil), nil
	}
	if pt := phaseTimerFrom(ctx); pt != nil {
		ctx = xref.WithStatsSink(ctx, pt)
	}
	locs, err := s.referenceLocations(ctx, resolver, path, line, col, p.Context.IncludeDeclaration)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if !errors.Is(err, xref.ErrNoSymbolAt) {
			s.logger.Printf("server: references at %s:%d:%d: %v", path, line, col, err)
			return nil, err
		}
		if locs, ok := s.packageNameReferencesFallback(ctx, p.TextDocument.URI, p.Position, p.Context.IncludeDeclaration); ok {
			return locs, nil
		}
		return protocol.LocationSlice(nil), nil
	}
	if len(locs) == 0 {
		if fb, ok := s.packageNameReferencesFallback(ctx, p.TextDocument.URI, p.Position, p.Context.IncludeDeclaration); ok {
			return fb, nil
		}
	}
	phaseTimerFrom(ctx).enter("toLSP")
	return s.withInterfaceCalls(ctx, resolver, path, line, col, s.toLSPLocations(ctx, locs)), nil
}

// packageNameReferencesFallback answers handleReferences' file-local
// fallback for a package-QUALIFIER identifier (the "os" in "os.Getenv"):
// the workspace facts index never records a *types.PkgName as an indexable
// symbol (it names an import, not a workspace declaration), so
// resolver.References either errors ("no symbol at this position") or,
// once the index does answer for some other reason, still cannot have
// found anything for this position -- either way this tries
// langfeat.PackageNameReferences against the type-checked file directly,
// mirroring definitionFallback's identical index-independent path on the
// definition side (see langfeat.PackageNameDefinition's doc for the same
// root cause). Scope is deliberately file-local, not workspace-wide: a
// package qualifier is local to the importing file by construction (see
// PackageNameReferences' doc), so this already closes the gap a user
// expects clicking a qualifier without needing the facts index at all. ok
// is false if offset is not on a *types.PkgName identifier, or nothing
// resolved.
func (s *Server) packageNameReferencesFallback(ctx context.Context, u uri.URI, pos protocol.Position, includeDecl bool) (protocol.LocationSlice, bool) {
	cf := s.identifierInFile(ctx, u, pos)
	if !cf.ok {
		return nil, false
	}
	ranges, err := langfeat.PackageNameReferences(cf.cp, cf.path, cf.offset, includeDecl)
	if err != nil {
		s.logger.Printf("server: package name references %s: %v", cf.path, err)
		return nil, false
	}
	if len(ranges) == 0 {
		return nil, false
	}
	out := make(protocol.LocationSlice, 0, len(ranges))
	for _, rg := range ranges {
		lspRange, ok := offsetRangeToLSP(cf.text, rg.StartOffset, rg.EndOffset)
		if !ok {
			continue
		}
		out = append(out, protocol.Location{URI: uri.File(cf.path), Range: lspRange})
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// handleImplementation answers textDocument/implementation.
// context.Canceled/DeadlineExceeded from resolver.Implementation propagates
// as-is (rpc's dispatchRequest already maps it to a requestCancelled
// response); every other error still tries implementationLiveFallback
// before answering, since that fallback covers both an ordinary "no symbol
// at this position" miss (xref.ErrNoSymbolAt) and the one genuine,
// documented failure mode below -- only when the fallback ALSO finds
// nothing does the error class decide the answer: an ordinary miss still
// degrades to an empty success, while any other error is surfaced to the
// client as an InternalError instead of silently answering empty.
func (s *Server) handleImplementation(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.ImplementationParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	resolver, ok := s.repairedResolver(ctx)
	if !ok {
		return nil, s.indexUnavailableError(ctx, "implementation")
	}
	path := p.TextDocument.URI.FsPath()
	line, col, ok := s.xrefPosition(path, p.Position)
	if !ok {
		return protocol.LocationSlice(nil), nil
	}
	phaseTimerFrom(ctx).enter("facts.Implementation")
	locs, err := s.implementationLocations(ctx, resolver, path, line, col)
	if err != nil {
		return s.implementationWithoutSymbol(ctx, &p, line, col, err)
	}
	phaseTimerFrom(ctx).enter("toLSP")
	return s.toLSPLocations(ctx, locs), nil
}

// implementationWithoutSymbol answers handleImplementation when the resolver
// failed with cause at line and col.
func (s *Server) implementationWithoutSymbol(ctx context.Context, p *protocol.ImplementationParams, line, col int, cause error) (any, error) {
	// context.Canceled/DeadlineExceeded propagates as-is: rpc's
	// dispatchRequest already maps it to a requestCancelled response, and
	// there is nothing useful to fall back to for a request the client itself
	// gave up on.
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return nil, cause
	}
	if method, ok := universeErrorAt(s.identifierAt(ctx, p.TextDocument.URI, p.Position)); ok {
		return s.errorImplementations(ctx, method)
	}
	// Every other error still tries implementationLiveFallback before
	// deciding how to answer: most are an ordinary "no symbol at this
	// position" miss (xref.ErrNoSymbolAt), but one specific, genuine failure
	// mode is resolver.Implementation needing to decode the QUERIED
	// interface/method's OWN declaring package's export data (never a
	// candidate's, which implementingTypes/implementedInterfaces already
	// tolerate -- see internal/xref's implDiag doc) -- a gap internal/xref's
	// doc.go documents and deliberately defers, since that package never sees
	// the LSP session's own live type-checked info. The file the cursor is in
	// is, by construction, the one the user has open, so
	// implementationLiveFallback answers straight from that live go/types
	// data instead -- logged first so a genuine facts-read failure the
	// fallback also fails to cover does not vanish silently.
	if !errors.Is(cause, xref.ErrNoSymbolAt) {
		s.logger.Printf("server: implementation at %s:%d:%d: %v", p.TextDocument.URI.FsPath(), line, col, cause)
	}
	if fb, ok := s.implementationLiveFallback(ctx, p.TextDocument.URI, p.Position); ok {
		return fb, nil
	}
	if errors.Is(cause, xref.ErrNoSymbolAt) {
		return protocol.LocationSlice(nil), nil
	}
	return nil, cause
}

// implementationLiveFallback answers handleImplementation when
// resolver.Implementation could not decode the QUERIED interface or
// method's own declaring package's export data. It resolves the same
// symbol directly from the currently open file's already live, type-
// checked go/types info (no export-data decode needed for the QUERIED
// side at all), then finds workspace-wide implementer candidates from
// EXISTING index data alone -- store.DB.LookupMethod plus
// index.MethodFingerprint, neither of which needs export data when a
// candidate's recorded fingerprint matches (see internal/index's
// registerMethodSet doc) -- without importing or modifying internal/xref
// or internal/index. Only the interface -> implementer(s) direction is
// covered (an interface method or the interface's own name): the reverse,
// concrete type -> interfaces direction is decode-based even in
// internal/xref itself (see implementedInterfaces' own doc for why), so a
// fingerprint-only fallback would gain nothing there. A candidate this
// pass cannot confirm by equal fingerprints (a signature mentioning type
// parameters, or a mismatch a decode could still resolve) is simply
// omitted, never guessed at; ok is false whenever there is nothing to
// add, letting the caller fall through to its existing empty result.
func (s *Server) implementationLiveFallback(ctx context.Context, u uri.URI, pos protocol.Position) (protocol.LocationSlice, bool) {
	ws := s.workspace()
	idx := s.idx.Load()
	if ws == nil || idx == nil {
		return nil, false
	}
	cf := s.identifierAt(ctx, u, pos)
	if !cf.ok {
		return nil, false
	}

	if fn, ok := langfeat.CallHierarchyFuncAt(cf.cp, cf.path, cf.offset); ok {
		return s.implementationLiveMethod(ctx, ws, idx, fn)
	}
	if tn, ok := typeNameAt(cf.cp, cf.path, cf.offset); ok {
		if named, ok := tn.Type().(*types.Named); ok && types.IsInterface(named) {
			return s.implementationLiveInterface(ctx, ws, idx, named)
		}
	}
	return nil, false
}

// universeErrorAt reports whether the identifier at cf is the predeclared
// error or, if method is set, its Error method.
func universeErrorAt(cf checkedFileResult) (method, ok bool) {
	if !cf.ok {
		return false, false
	}
	universe := types.Universe.Lookup("error")
	switch obj := objectAt(cf.cp, cf.path, cf.offset).(type) {
	case *types.TypeName:
		return false, obj == universe
	case *types.Func:
		return true, obj.Pkg() == nil && obj.Name() == "Error"
	}
	return false, false
}

// errorImplementations answers an implementation query on the predeclared
// error, or on its Error method if method is set, from every session.
func (s *Server) errorImplementations(ctx context.Context, method bool) (protocol.LocationSlice, error) {
	found, err := s.onceRecorded(ctx, func() ([]xref.Location, error) {
		var locs []xref.Location
		for _, session := range s.sessions() {
			resolver := session.resolver()
			if resolver == nil {
				continue
			}
			found, err := resolver.ErrorImplementations(ctx, method)
			if err != nil {
				return nil, err
			}
			locs = append(locs, found...)
		}
		return sortedLocations(locs), nil
	})
	if err != nil {
		return nil, err
	}
	return s.toLSPLocations(ctx, found), nil
}

// objectAt returns what the identifier enclosing offset denotes, nil if there
// is none.
func objectAt(cp *check.CheckedPackage, file string, offset int) types.Object {
	var astFile *ast.File
	for _, f := range cp.Files() {
		if tf := cp.FileSet().File(f.Pos()); tf != nil && tf.Name() == file {
			astFile = f
			break
		}
	}
	if astFile == nil {
		return nil
	}
	tf := cp.FileSet().File(astFile.Pos())
	if offset < 0 || offset > tf.Size() {
		return nil
	}
	path, _ := astutil.PathEnclosingInterval(astFile, tf.Pos(offset), tf.Pos(offset))
	for _, n := range path {
		if id, ok := n.(*ast.Ident); ok {
			return cp.Declared(cp.Info().ObjectOf(id))
		}
	}
	return nil
}

// typeNameAt resolves the identifier at offset (a byte offset from the
// start of file) to the declared, not predeclared, type it denotes.
func typeNameAt(cp *check.CheckedPackage, file string, offset int) (*types.TypeName, bool) {
	tn, ok := objectAt(cp, file, offset).(*types.TypeName)
	return tn, ok && tn.Pkg() != nil
}

// implementationLiveMethod is implementationLiveFallback's counterpart to
// internal/xref's implementationOfMethod, sourced from fn's live
// *types.Signature instead of a decoded one: fn's receiver -- present for
// an interface method too, since go/types synthesizes one whose type is
// the interface itself, exactly as internal/xref's own methodReceiver
// relies on -- picks the interface -> implementers direction this
// fallback answers; anything else (a concrete method, or a receiver-less
// func) is left to the caller's existing empty result.
func (s *Server) implementationLiveMethod(ctx context.Context, ws *workspace, idx *indexState, fn *types.Func) (protocol.LocationSlice, bool) {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil, false
	}
	recvType := sig.Recv().Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	named, ok := recvType.(*types.Named)
	if !ok || !types.IsInterface(named) {
		return nil, false
	}
	iface, ok := named.Underlying().(*types.Interface)
	if !ok {
		return nil, false
	}
	names, fps, ok := liveInterfaceFingerprints(named, iface)
	if !ok {
		return nil, false
	}
	candidates, ok := s.liveMethodCandidates(ctx, idx, names, fps)
	if !ok {
		return nil, false
	}
	seen := make(map[protocol.Location]bool)
	var out protocol.LocationSlice
	for _, byName := range candidates {
		entries := byName[fn.Name()]
		if len(entries) == 0 {
			continue
		}
		loc, ok := s.liveSymbolLocation(ws, idx, entries[0].MethodPkgHash, entries[0].MethodIDHash)
		if !ok || seen[loc] {
			continue
		}
		seen[loc] = true
		out = append(out, loc)
	}
	return out, len(out) > 0
}

// implementationLiveInterface is implementationLiveFallback's counterpart
// to internal/xref's implementationsOfInterfaceTarget, sourced from named's
// live *types.Interface instead of a decoded one. Unlike
// implementationsOfInterfaceTarget it does not also look for embedding
// interfaces: that direction's own candidate confirmation
// (embeddingInterfaces) is decode-based in internal/xref for a reason
// unrelated to the queried side's own decode (see its doc), so this
// narrower, index-only fallback gains nothing by attempting it.
func (s *Server) implementationLiveInterface(ctx context.Context, ws *workspace, idx *indexState, named *types.Named) (protocol.LocationSlice, bool) {
	iface, ok := named.Underlying().(*types.Interface)
	if !ok {
		return nil, false
	}
	names, fps, ok := liveInterfaceFingerprints(named, iface)
	if !ok {
		return nil, false
	}
	candidates, ok := s.liveMethodCandidates(ctx, idx, names, fps)
	if !ok {
		return nil, false
	}
	var out protocol.LocationSlice
	for key := range candidates {
		loc, ok := s.liveSymbolLocation(ws, idx, key.PkgHash, key.TypeSymbolIDHash)
		if !ok {
			continue
		}
		out = append(out, loc)
	}
	return out, len(out) > 0
}

// liveInterfaceFingerprints computes named/iface's own method names and
// canonical signature fingerprints directly from live go/types data,
// using the exported index.MethodFingerprint -- the exact function
// internal/index used at index time to record what a genuine implementer's
// own entries carry, so the two compare equal without decoding anything. ok
// is false for the empty interface (interface{}/any -- every type trivially
// implements it; the same exclusion internal/xref's
// implementationsOfInterfaceTarget applies) or a generic interface, whose
// signatures an implementer's do not equal.
func liveInterfaceFingerprints(named *types.Named, iface *types.Interface) (names []string, fps map[string]uint64, ok bool) {
	if iface.NumMethods() == 0 || named.TypeParams().Len() > 0 {
		return nil, nil, false
	}
	names = make([]string, iface.NumMethods())
	fps = make(map[string]uint64, iface.NumMethods())
	for i := 0; i < iface.NumMethods(); i++ {
		fn := iface.Method(i)
		sig, ok := fn.Type().(*types.Signature)
		if !ok {
			return nil, nil, false
		}
		names[i] = fn.Name()
		fps[fn.Name()] = index.MethodFingerprint(sig)
	}
	return names, fps, true
}

// liveCandKey identifies one indexed candidate type, mirroring internal/
// xref's own candidateKey (unexported there) -- reimplemented here since
// this fallback intentionally never imports internal/xref (see
// implementationLiveFallback's doc).
type liveCandKey struct {
	PkgHash          uint64
	TypeSymbolIDHash uint64
}

// liveMethodCandidates returns, for every candidate concrete type
// recorded under ALL of names in idx's method index (an intersection: a
// real implementer must have every one of them), its store.MethodEntry
// occurrences per name -- mirroring internal/xref's
// candidatesByAllMethods plus its own methodEntriesOfKind Kind-filtering
// (both unexported there), built entirely from store.DB's exported
// LookupMethod and facts blobs. Each candidate is additionally confirmed
// against fps right here (internal/xref's own confirmation is a separate
// pass after gathering; this fallback has no decode fallback to defer
// to, so an unconfirmed candidate is dropped immediately instead of kept
// as an unconfirmed survivor). ok is false only when ctx is canceled
// partway through; a genuinely empty result is a non-error empty map.
func (s *Server) liveMethodCandidates(ctx context.Context, idx *indexState, names []string, fps map[string]uint64) (map[liveCandKey]map[string][]store.MethodEntry, bool) {
	result := make(map[liveCandKey]map[string][]store.MethodEntry)
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, false
		}
		entries, err := idx.db.LookupMethod(ctx, name)
		if err != nil {
			return nil, false
		}
		set := make(map[liveCandKey][]store.MethodEntry)
		want := fps[name]
		for _, e := range entries {
			if e.Fingerprint == 0 || e.Fingerprint != want {
				continue
			}
			if !s.liveSymbolKindIs(idx, e.PkgHash, e.TypeSymbolIDHash, index.KindType) {
				continue
			}
			if !s.liveSymbolKindIs(idx, e.MethodPkgHash, e.MethodIDHash, index.KindMethod) {
				continue
			}
			key := liveCandKey{PkgHash: e.PkgHash, TypeSymbolIDHash: e.TypeSymbolIDHash}
			set[key] = append(set[key], e)
		}
		if i == 0 {
			for k, es := range set {
				result[k] = map[string][]store.MethodEntry{name: es}
			}
			continue
		}
		for k := range result {
			es, ok := set[k]
			if !ok {
				delete(result, k)
				continue
			}
			result[k][name] = es
		}
		if len(result) == 0 {
			return result, true
		}
	}
	return result, true
}

// liveFactsView returns pkgHash's facts blob as a store.View, mirroring
// internal/xref's own unitBlob (unexported there) but reading directly
// through store.DB/store.CAS's exported API (see implementationLiveMethod's
// doc for why this fallback avoids internal/xref entirely). ok is false
// for any read failure (package not indexed, blob missing, or a decode
// error), treated as an ordinary "this candidate cannot be confirmed"
// miss rather than aborting the whole query, the same tolerance
// internal/xref's own symbolByHash callers apply.
func (s *Server) liveFactsView(idx *indexState, pkgHash uint64) (*store.View, bool) {
	ptr, err := idx.db.GetUnit(context.Background(), pkgHash)
	if err != nil {
		return nil, false
	}
	blob, ok, err := idx.cas.Get(context.Background(), ptr.BlobKey)
	if err != nil || !ok {
		return nil, false
	}
	u, err := store.DecodeUnitBlob(blob)
	if err != nil {
		return nil, false
	}
	v, err := store.NewView(u.Facts)
	if err != nil {
		return nil, false
	}
	return v, true
}

// liveSymbolKindIs reports whether idHash's symbol in pkgHash's facts is
// recorded with kind want, the same Kind check internal/xref's own
// methodEntriesOfKind applies to filter a stale append-only posting (see
// its doc) before this fallback's fingerprint-only confirmation trusts
// it.
func (s *Server) liveSymbolKindIs(idx *indexState, pkgHash, idHash uint64, want uint8) bool {
	v, ok := s.liveFactsView(idx, pkgHash)
	if !ok {
		return false
	}
	sym, found := v.LookupSymbol(idHash)
	return found && sym.Kind() == want
}

// liveSymbolLocation resolves idHash's declaration in pkgHash's facts to
// an LSP Location, joining a relative stored path onto ws.root exactly as
// internal/xref's own absPath does for RelativeIndexPaths, then applying
// the same dirty-buffer correction toLSPLocations/correctResultLocation
// already give every other cross-reference result.
func (s *Server) liveSymbolLocation(ws *workspace, idx *indexState, pkgHash, idHash uint64) (protocol.Location, bool) {
	v, ok := s.liveFactsView(idx, pkgHash)
	if !ok {
		return protocol.Location{}, false
	}
	sym, found := v.LookupSymbol(idHash)
	if !found {
		return protocol.Location{}, false
	}
	storedPath, err := v.FileAt(int(sym.FileIdx()))
	if err != nil {
		return protocol.Location{}, false
	}
	file := storedPath
	if RelativeIndexPaths(ws.root) && !filepath.IsAbs(storedPath) {
		file = filepath.Join(ws.root, storedPath)
	}
	nameLen := int64(len(sym.Name()))
	if nameLen > math.MaxUint32 {
		return protocol.Location{}, false
	}
	endCol := sym.Col() + uint32(nameLen)
	if endCol < sym.Col() {
		return protocol.Location{}, false
	}
	loc := xref.Location{File: file, Line: sym.Line(), Col: sym.Col(), EndCol: endCol}
	return s.correctResultLocation(loc)
}

func (s *Server) handleWorkspaceSymbol(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.WorkspaceSymbolParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	infos, ok, err := s.workspaceSymbols(ctx, p.Query)
	if !ok {
		return nil, s.indexUnavailableError(ctx, "workspace symbol")
	}
	if err != nil {
		// Unlike Definition/References/Implementation, a WorkspaceSymbol
		// error is never an ordinary "nothing at this position" miss (it
		// takes no position at all) — it always means a genuine DB lookup
		// failure, so it is always worth logging.
		s.logger.Printf("server: workspace symbol %q: %v", p.Query, err)
		return protocol.SymbolInformationSlice(nil), nil
	}
	out := make(protocol.SymbolInformationSlice, 0, len(infos))
	for _, info := range infos {
		loc, ok := s.correctResultLocation(info.Location)
		if !ok {
			continue
		}
		out = append(out, protocol.SymbolInformation{
			BaseSymbolInformation: protocol.BaseSymbolInformation{
				Name:          info.Name,
				Kind:          workspaceSymbolKind(info.Kind),
				ContainerName: &info.Container,
			},
			Location: loc,
		})
	}
	return out, nil
}
