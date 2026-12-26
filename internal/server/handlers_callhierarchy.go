package server

// This file implements call hierarchy (textDocument/prepareCallHierarchy,
// callHierarchy/incomingCalls, callHierarchy/outgoingCalls).
//
// prepareCallHierarchy and outgoingCalls both resolve through
// checkedFile/resolveCheckedPackage -- the same on-demand, single-package
// type-check engine hover/completion already use -- so they see unsaved
// overlay edits and never require the workspace facts index to be built.
// incomingCalls instead answers from the persisted reverse reference index
// (internal/xref.Resolver.References, built over internal/store's
// PostingsFor postings), the same machinery textDocument/references uses,
// and so shares its readiness contract: while the index is still building,
// it answers indexUnavailableError (LSPErrorCodesRequestFailed) rather than
// an empty result -- see resolverOrWarn's doc for why an empty result is
// unsafe there.

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"os"
	"path/filepath"
	"sort"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/xref"
)

// callHierarchyTarget resolves an LSP TextDocumentPositionParams-shaped
// request (u, pos) to the *types.Func at the cursor, via checkedFile and
// langfeat.CallHierarchyFuncAt. Both handlePrepareCallHierarchy (from the
// query position) and handleOutgoingCalls (from the item's own declaring
// position, re-resolving what prepare/incoming already found) share this.
func (s *Server) callHierarchyTarget(ctx context.Context, u uri.URI, pos protocol.Position) (checkedFileResult, *types.Func, bool) {
	cf := s.identifierAt(ctx, u, pos)
	if !cf.ok {
		return cf, nil, false
	}
	fn, ok := langfeat.CallHierarchyFuncAt(cf.cp, cf.path, cf.offset)
	if !ok {
		return cf, nil, false
	}
	return cf, fn, true
}

// callHierarchyItem builds the protocol.CallHierarchyItem for fn, resolved
// against cp: same-package via cp's own AST (langfeat.FuncDeclaration),
// cross-package through the workspace facts index or internal/depcheck
// (crossPackageFuncLocation) -- the identical chain
// typeDefinitionCrossPackage uses for a named type's declaration, applied
// here to a func/method's own declaration instead.
//
// err is non-nil only when crossPackageFuncLocation reports the target is a
// root-package declaration the facts index cannot yet answer because it has
// not finished building — the same indexUnavailableError signal references/
// implementation/rename already use, so callHierarchyItem's own callers
// (prepare, outgoing calls) can fail the whole request instead of silently
// dropping just that one item, indistinguishable from a genuine miss.
func (s *Server) callHierarchyItem(ctx context.Context, cp *check.CheckedPackage, fn *types.Func) (protocol.CallHierarchyItem, bool, error) {
	info, err := langfeat.FuncDeclaration(cp, fn)
	if err != nil {
		s.logger.Printf("server: call hierarchy declaration for %s: %v", fn.Name(), err)
		return protocol.CallHierarchyItem{}, false, nil
	}
	if info == nil {
		return protocol.CallHierarchyItem{}, false, nil
	}

	var loc protocol.Location
	var ok bool
	if info.SameFile != "" {
		loc, ok = s.sameFileCallHierarchyLocation(info.SameFile, info.Range)
	} else {
		var unavailable bool
		loc, ok, unavailable = s.crossPackageFuncLocation(ctx, info.PkgPath, info.ObjPath)
		if unavailable {
			return protocol.CallHierarchyItem{}, false, s.indexUnavailableError(ctx, "call hierarchy")
		}
	}
	if !ok {
		return protocol.CallHierarchyItem{}, false, nil
	}

	detail := callHierarchyDetail(fn.Pkg().Path(), loc.URI.FsPath())
	return protocol.CallHierarchyItem{
		Name:           fn.Name(),
		Kind:           protocol.SymbolKindFunction,
		Detail:         &detail,
		URI:            loc.URI,
		Range:          loc.Range,
		SelectionRange: loc.Range,
	}, true, nil
}

// sameFileCallHierarchyLocation converts a same-package FuncDeclInfo (byte
// offsets against file's own current buffer) into an LSP location, the same
// pattern typeDefinitionSameFile/samePackageDefinitionLocation already use.
func (s *Server) sameFileCallHierarchyLocation(file string, r langfeat.Range) (protocol.Location, bool) {
	text, err := s.overlay.ReadFile(file)
	if err != nil {
		s.logger.Printf("server: call hierarchy declaration read %s: %v", file, err)
		return protocol.Location{}, false
	}
	rng, ok := offsetRangeToLSP(text, r.StartOffset, r.EndOffset)
	if !ok {
		return protocol.Location{}, false
	}
	return protocol.Location{URI: uri.File(file), Range: rng}, true
}

// crossPackageFuncLocation resolves the func/method identified by
// (pkgPath, objPath) to an LSP Location: through the workspace facts index
// when pkgPath is a root package (resolver.TypeDeclaration, despite its
// name, is a plain (pkgPath, objPath) -> Location lookup with no
// type-specific behavior -- the same one typeDefinitionCrossPackage already
// uses for a named type), falling back to ws.depProvider for a standard
// library or module dependency package otherwise.
//
// A root package's declaration waits for an index being built. unavailable is
// true only when there is none to wait for (resolverOrWarn's ok=false):
// dependencyFuncDeclaration always declines a root package regardless of
// index readiness (see its own doc), so ok=false there does not by itself
// mean "no declaration exists" -- see isRootPackage's doc for why this
// distinction matters to every caller of this method.
func (s *Server) crossPackageFuncLocation(ctx context.Context, pkgPath, objPath string) (loc protocol.Location, ok, unavailable bool) {
	resolver, resolverOK := s.declaringResolver(ctx, pkgPath)
	if resolverOK {
		if loc, ok := resolver.TypeDeclaration(ctx, pkgPath, objPath); ok {
			if pl, ok := s.correctResultLocation(loc); ok {
				return pl, true, false
			}
		}
	}
	if pl, ok := s.dependencyFuncDeclaration(ctx, pkgPath, objPath); ok {
		return pl, true, false
	}
	return protocol.Location{}, false, !resolverOK && s.isRootPackage(pkgPath)
}

// dependencyFuncDeclaration is crossPackageFuncLocation's fallback for a
// func/method declared in a standard library or module dependency package,
// mirroring dependencyTypeDeclaration's identical mechanism and validation
// for a named type's declaration.
func (s *Server) dependencyFuncDeclaration(ctx context.Context, pkgPath, objPath string) (protocol.Location, bool) {
	ws := s.workspace()
	if ws == nil {
		return protocol.Location{}, false
	}
	if pkg, ok := ws.snap.Packages[pkgPath]; ok && pkg.Root {
		return protocol.Location{}, false
	}
	id, fset, err := ws.depProvider.DeclAt(ctx, pkgPath, objPath)
	if err != nil {
		s.logger.Printf("server: dependency call hierarchy declaration %s#%s: %v", pkgPath, objPath, err)
		return protocol.Location{}, false
	}
	start := fset.Position(id.Pos())
	end := fset.Position(id.End())
	// Bounds checked inline, right before the uint32 conversions below,
	// rather than through a separate helper: gosec's G115 flow analysis
	// only recognizes a prior range check as covering a conversion within
	// the SAME function body, matching the identical inlined pattern
	// dependencyDefinition (handlers_xref.go) and dependencyTypeDeclaration
	// (handlers_nav.go) already use for their own depcheck results.
	if _, err := os.Stat(start.Filename); err != nil {
		s.logger.Printf("server: dependency call hierarchy declaration %s#%s: declaration source %s: %v", pkgPath, objPath, start.Filename, err)
		return protocol.Location{}, false
	}
	if start.Line <= 0 || int64(start.Line) > math.MaxUint32 ||
		start.Column <= 0 || int64(start.Column) > math.MaxUint32 ||
		end.Column <= 0 || int64(end.Column) > math.MaxUint32 {
		return protocol.Location{}, false
	}
	loc := xref.Location{File: start.Filename, Line: uint32(start.Line), Col: uint32(start.Column), EndCol: uint32(end.Column)}
	return s.correctResultLocation(loc)
}

// handlePrepareCallHierarchy answers textDocument/prepareCallHierarchy: the
// enclosing function/method at the cursor, per gopls's own
// callHierarchyFuncAtRange -- any identifier resolving to a *types.Func,
// whether it names a declaration or a call site.
func (s *Server) handlePrepareCallHierarchy(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.CallHierarchyPrepareParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	cf, fn, ok := s.callHierarchyTarget(ctx, p.TextDocument.URI, p.Position)
	if !ok {
		return s.builtinCallHierarchy(cf), nil
	}
	item, ok, err := s.callHierarchyItem(ctx, cf.cp, fn)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []protocol.CallHierarchyItem(nil), nil
	}
	return []protocol.CallHierarchyItem{item}, nil
}

// builtinCallHierarchy returns the item of the predeclared function cf is
// on, nil if it is on none.
func (s *Server) builtinCallHierarchy(cf checkedFileResult) []protocol.CallHierarchyItem {
	if !cf.ok {
		return nil
	}
	name, info, ok := langfeat.CallHierarchyBuiltinAt(cf.cp, cf.path, cf.offset)
	if !ok {
		return nil
	}
	declared, ok := builtinDefLocation(s.logger, info)
	if !ok {
		return nil
	}
	loc, ok := s.correctResultLocation(declared)
	if !ok {
		return nil
	}
	detail := filepath.Base(info.Filename)
	return []protocol.CallHierarchyItem{{
		Name:           name,
		Kind:           protocol.SymbolKindFunction,
		Detail:         &detail,
		URI:            loc.URI,
		Range:          loc.Range,
		SelectionRange: loc.Range,
	}}
}

// handleOutgoingCalls answers callHierarchy/outgoingCalls: every call fn's
// own declaration makes, aggregated by callee (langfeat.OutgoingCalls),
// resolved to protocol.CallHierarchyOutgoingCall via the same
// callHierarchyItem chain prepare uses for the queried item itself.
func (s *Server) handleOutgoingCalls(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.CallHierarchyOutgoingCallsParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	cf, fn, ok := s.callHierarchyTarget(ctx, p.Item.URI, p.Item.Range.Start)
	if !ok {
		return []protocol.CallHierarchyOutgoingCall(nil), nil
	}
	calls, err := langfeat.OutgoingCalls(cf.cp, fn)
	if err != nil {
		s.logger.Printf("server: outgoing calls %s: %v", cf.path, err)
		return []protocol.CallHierarchyOutgoingCall(nil), nil
	}

	out := make([]protocol.CallHierarchyOutgoingCall, 0, len(calls))
	for _, c := range calls {
		item, ok, err := s.callHierarchyItem(ctx, cf.cp, c.Callee)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		ranges := make([]protocol.Range, 0, len(c.FromRanges))
		for _, r := range c.FromRanges {
			if rng, ok := offsetRangeToLSP(cf.text, r.StartOffset, r.EndOffset); ok {
				ranges = append(ranges, rng)
			}
		}
		if len(ranges) == 0 {
			continue
		}
		out = append(out, protocol.CallHierarchyOutgoingCall{To: item, FromRanges: ranges})
	}
	sortCallHierarchyItems(out, func(i int) protocol.Location {
		return protocol.Location{URI: out[i].To.URI, Range: out[i].To.Range}
	})
	return out, nil
}

// handleIncomingCalls answers callHierarchy/incomingCalls: every reference
// to the queried item's own symbol (resolver.References, the same reverse
// reference index textDocument/references uses -- including its
// interface/concrete-method union, so a call reached only through an
// interface a concrete method satisfies is included, matching gopls's own
// IncomingCalls), folded into each reference's own enclosing function
// declaration (foldIncomingCalls).
func (s *Server) handleIncomingCalls(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.CallHierarchyIncomingCallsParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	resolver, ok := s.repairedResolver(ctx)
	if !ok {
		return nil, s.indexUnavailableError(ctx, "call hierarchy incoming calls")
	}
	path := p.Item.URI.FsPath()
	if calls, ok := s.excludedIncomingCalls(ctx, path, p.Item.SelectionRange.Start); ok {
		return calls, nil
	}
	line, col, ok := s.xrefPosition(path, p.Item.Range.Start)
	if !ok {
		return []protocol.CallHierarchyIncomingCall(nil), nil
	}
	locs, err := s.referenceLocations(ctx, resolver, path, line, col, false)
	if err != nil {
		s.logger.Printf("server: call hierarchy incoming calls at %s:%d:%d: %v", path, line, col, err)
		return []protocol.CallHierarchyIncomingCall(nil), nil
	}
	return s.foldIncomingCalls(ctx, s.withInterfaceCallSites(ctx, resolver, path, line, col, locs)), nil
}

// chSourceFile is foldIncomingCalls' per-file cache entry: text and its
// parsed AST (current overlay content if open, disk otherwise -- see
// s.overlay.ReadFile), a line-start table and UTF16PositionConverter built
// once from it (mirroring xrefFileEntry's identical pair for the plain
// references path, see position.go), plus the dirty-buffer line correction
// inputs (correctResultRange's identical dirtyLines/dirtyLineMap pair) --
// all computed once and reused for every reference the file contributes,
// rather than once per reference the way rangeAndOffset's own predecessor
// (xrefRangeToLSP + byteOffsetForPosition) otherwise recomputes from byte 0
// every time.
type chSourceFile struct {
	text         []byte
	fset         *token.FileSet
	astFile      *ast.File // nil if file could not be parsed at all
	pkgPath      string
	lineStarts   []int
	conv         *overlay.UTF16PositionConverter
	saved        []byte
	dirty        []byte
	dirtyLinesOK bool
}

// rangeAndOffset converts a facts-index span (line, [col, endCol) 1-based
// byte columns) on sf's file into an LSP Range plus its start byte offset,
// applying sf's dirty-buffer line correction first -- sf's own cached
// counterpart to xrefRangeToLSP followed by byteOffsetForPosition on its
// Start, the pair foldIncomingCallsForFile used to rescan text from byte 0
// per location before this cache existed. Mirrors xrefFileEntry.rangeFor's
// identical mechanism for the plain references path (position.go), also
// returning the start offset since enclosingCallItem needs it directly
// rather than re-deriving it from the Range just computed.
func (sf *chSourceFile) rangeAndOffset(line, col, endCol uint32) (protocol.Range, int, bool) {
	if sf.dirtyLinesOK {
		if mapped, ok := dirtyLineMap(sf.saved, sf.dirty, line); ok {
			line = mapped
		}
	}
	startOff, ok := offsetForLineCol(sf.lineStarts, len(sf.text), line, col)
	if !ok {
		return protocol.Range{}, 0, false
	}
	endOff, ok := offsetForLineCol(sf.lineStarts, len(sf.text), line, endCol)
	if !ok {
		return protocol.Range{}, 0, false
	}
	start, ok := sf.conv.Position(startOff)
	if !ok {
		return protocol.Range{}, 0, false
	}
	end, ok := sf.conv.Position(endOff)
	if !ok {
		return protocol.Range{}, 0, false
	}
	return protocol.Range{Start: start, End: end}, startOff, true
}

// incomingCallsPartial is foldIncomingCalls' per-file result, built by
// exactly one goroutine (see its own doc) and merged into the caller's
// shared calls/order after every file's goroutine has returned: since an
// enclosing function declaration is always in the same file as the
// reference it encloses (enclosingCallItem's own item.URI is always loc.File
// -- see its doc), two different files' partials can never share a key,
// so merging is a plain, lock-free append.
type incomingCallsPartial struct {
	calls map[protocol.Location]*protocol.CallHierarchyIncomingCall
	order []protocol.Location
}

// foldIncomingCalls converts locs (raw reference locations from
// resolver.References) into gopls's own IncomingCalls shape: one entry per
// distinct enclosing function declaration, with FromRanges collecting every
// reference inside it (enclosingCallItem's dedup key), sorted by that
// declaration's own location for a deterministic result order. Locations
// are grouped by referencing file and each file's group folded in its own
// goroutine (bounded by xrefConcurrencyLimit, shared with toLSPLocations),
// parsing each distinct file at most once via its own chSourceFileFor cache
// -- one goroutine per file, so no cache map is ever mutated concurrently --
// matching O(result files) rather than O(results) the same way the
// sequential version did.
func (s *Server) foldIncomingCalls(ctx context.Context, locs []xref.Location) []protocol.CallHierarchyIncomingCall {
	byFile := make(map[string][]int, len(locs))
	for i, loc := range locs {
		byFile[loc.File] = append(byFile[loc.File], i)
	}

	files := make([]string, 0, len(byFile))
	for f := range byFile {
		files = append(files, f)
	}
	partials := make([]incomingCallsPartial, len(files))

	var g errgroup.Group
	g.SetLimit(xrefConcurrencyLimit())
	for i, file := range files {
		g.Go(func() error {
			partials[i] = s.foldIncomingCallsForFile(ctx, file, byFile[file], locs)
			return nil
		})
	}
	_ = g.Wait() // foldIncomingCallsForFile never returns an error; ctx cancellation is checked per file instead (see its own doc).

	calls := make(map[protocol.Location]*protocol.CallHierarchyIncomingCall)
	var order []protocol.Location
	for _, p := range partials {
		for _, key := range p.order {
			calls[key] = p.calls[key]
		}
		order = append(order, p.order...)
	}

	sort.Slice(order, func(i, j int) bool { return compareLocation(order[i], order[j]) })
	out := make([]protocol.CallHierarchyIncomingCall, 0, len(order))
	for _, key := range order {
		out = append(out, *calls[key])
	}
	return out
}

// foldIncomingCallsForFile is foldIncomingCalls' per-file worker: it folds
// file's own locations (locs[i] for i in idxs) into a local
// incomingCallsPartial, converting each via sf's own rangeAndOffset (O(line)
// per location against sf's cached line-start table and position converter,
// rather than rescanning file from byte 0 per location), scoped to one file
// so it owns its own chSourceFile cache with no synchronization. ctx is
// checked once before starting file (matching the sequential version's own
// per-location check, coarsened to per-file now that files run
// concurrently) and does not stop mid-file otherwise, since a single file's
// own reference count is always small relative to a whole result -- unlike
// toLSPLocationsForFile, whose per-file location count can itself be very
// large in a plain (non-folding) references result.
func (s *Server) foldIncomingCallsForFile(ctx context.Context, file string, idxs []int, locs []xref.Location) incomingCallsPartial {
	p := incomingCallsPartial{calls: make(map[protocol.Location]*protocol.CallHierarchyIncomingCall)}
	if err := ctx.Err(); err != nil {
		return p
	}
	cache := make(map[string]*chSourceFile, 1)
	sf := s.chSourceFileFor(file, cache)
	if sf == nil || sf.astFile == nil {
		return p
	}
	for _, idx := range idxs {
		loc := locs[idx]
		fromRange, offset, ok := sf.rangeAndOffset(loc.Line, loc.Col, loc.EndCol)
		if !ok {
			continue
		}
		item, ok := enclosingCallItem(sf.fset, sf.astFile, sf.text, loc.File, sf.pkgPath, offset)
		if !ok {
			continue
		}

		key := protocol.Location{URI: item.URI, Range: item.Range}
		call, exists := p.calls[key]
		if !exists {
			call = &protocol.CallHierarchyIncomingCall{From: item}
			p.calls[key] = call
			p.order = append(p.order, key)
		}
		call.FromRanges = append(call.FromRanges, fromRange)
	}
	return p
}

// chSourceFileFor returns path's cached chSourceFile, parsing it (via the
// current overlay content, dirty-corrected against its on-disk facts-index
// content if it has unsaved edits) on first use. A read or parse failure is
// logged and cached as nil/no-AST respectively, so foldIncomingCalls' every
// reference originating in path is dropped from the result with a visible
// trace instead of silently -- see its own "sf == nil || sf.astFile == nil"
// check.
//
// Caching a read failure as nil here is sound despite never being retried
// within this same call: cache is foldIncomingCalls' own local map, built
// fresh for each callHierarchy/incomingCalls request and discarded when it
// returns (see its doc), so a transient failure (e.g. a file mid-rename)
// only ever costs the ONE request it happened during -- the very next
// incomingCalls request re-reads path from scratch, not this stale nil.
func (s *Server) chSourceFileFor(path string, cache map[string]*chSourceFile) *chSourceFile {
	if sf, ok := cache[path]; ok {
		return sf
	}
	saved, dirty, dirtyOK := s.dirtyLines(path)
	text := dirty
	if !dirtyOK {
		t, err := s.overlay.ReadFile(path)
		if err != nil {
			s.logger.Printf("server: call hierarchy incoming calls: read %s: %v (every reference in this file is dropped from the result)", path, err)
			cache[path] = nil
			return nil
		}
		text = t
	}
	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, path, text, 0)
	if err != nil {
		s.logger.Printf("server: call hierarchy incoming calls: parse %s: %v (every reference in this file is dropped from the result)", path, err)
	}
	pkgPath, _ := s.pkgPathForFile(path)
	sf := &chSourceFile{
		text:         text,
		fset:         fset,
		astFile:      astFile,
		pkgPath:      pkgPath,
		lineStarts:   buildLineStarts(text),
		conv:         overlay.NewUTF16PositionConverter(text),
		saved:        saved,
		dirty:        dirty,
		dirtyLinesOK: dirtyOK,
	}
	cache[path] = sf
	return sf
}

// enclosingCallItem builds the CallHierarchyItem representing the function
// call at offset (a byte offset into text, astFile's parsed content):
// gopls's own enclosingNodeCallItem algorithm (golang.org/x/tools/gopls's
// internal/golang/call_hierarchy.go) walking astutil.PathEnclosingInterval
// from offset's innermost enclosing node outward, letting each of
// *ast.FuncDecl, *ast.FuncLit, and *ast.ValueSpec overwrite the previous
// match in turn -- so the OUTERMOST of these ever seen wins. A named
// function's own FuncDecl always wins over any FuncLit nested inside it
// (gopls folds a named function and every literal nested inside it into one
// call hierarchy entity), and a FuncLit wins over an inner ValueSpec (a
// local var's own initializer), because each is only ever overwritten by a
// node found LATER in the innermost-to-outermost walk.
// Only a call with no enclosing FuncDecl/FuncLit/ValueSpec at all (which
// cannot happen for real Go source: every statement lives inside some file-
// level declaration) keeps the package-level fallback this starts from.
func enclosingCallItem(fset *token.FileSet, astFile *ast.File, text []byte, filePath, pkgPath string, offset int) (protocol.CallHierarchyItem, bool) {
	tf := fset.File(astFile.Pos())
	if tf == nil || offset < 0 || offset > tf.Size() {
		return protocol.CallHierarchyItem{}, false
	}
	pos := tf.Pos(offset)
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)

	name := astFile.Name.Name
	kind := protocol.SymbolKindPackage
	start, end := astFile.Name.Pos(), astFile.Name.End()

	for _, n := range path {
		switch node := n.(type) {
		case *ast.FuncDecl:
			name = node.Name.Name
			start, end = node.Name.Pos(), node.Name.End()
			kind = protocol.SymbolKindFunction
		case *ast.FuncLit:
			name = "func"
			start, end = node.Pos(), node.Type.End()
			kind = protocol.SymbolKindFunction
		case *ast.ValueSpec:
			name = "init"
			start, end = node.Names[0].Pos(), node.Names[len(node.Names)-1].End()
			kind = protocol.SymbolKindVariable
		}
	}

	rng, ok := offsetRangeToLSP(text, tf.Offset(start), tf.Offset(end))
	if !ok {
		return protocol.CallHierarchyItem{}, false
	}

	detail := callHierarchyDetail(pkgPath, filePath)
	return protocol.CallHierarchyItem{
		Name:           name,
		Kind:           kind,
		Detail:         &detail,
		URI:            uri.File(filePath),
		Range:          rng,
		SelectionRange: rng,
	}, true
}

// callHierarchyDetail builds a CallHierarchyItem.Detail string in gopls's
// own "pkgPath • basename" shape (see gopls's callHierarchyItemDetail),
// omitting the package segment when pkgPath is unknown (enclosingCallItem's
// package-level fallback, when s.pkgPathForFile could not resolve one).
func callHierarchyDetail(pkgPath, filePath string) string {
	base := filepath.Base(filePath)
	if pkgPath == "" {
		return base
	}
	return check.ImportPath(pkgPath) + " • " + base
}

// compareLocation orders two protocol.Location values by URI then by
// range start, for foldIncomingCalls'/sortCallHierarchyItems' deterministic
// result ordering.
func compareLocation(a, b protocol.Location) bool {
	if a.URI != b.URI {
		return a.URI < b.URI
	}
	if a.Range.Start.Line != b.Range.Start.Line {
		return a.Range.Start.Line < b.Range.Start.Line
	}
	return a.Range.Start.Character < b.Range.Start.Character
}

// sortCallHierarchyItems sorts items in place by the protocol.Location
// locAt(i) reports for each index i, via compareLocation.
func sortCallHierarchyItems(items []protocol.CallHierarchyOutgoingCall, locAt func(i int) protocol.Location) {
	sort.Slice(items, func(i, j int) bool { return compareLocation(locAt(i), locAt(j)) })
}
