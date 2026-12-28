package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/diff"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/typecheck"
	"github.com/sivchari/golance/internal/xref"
)

// registerNavHandlers registers the navigation and light editing-support LSP
// methods this file implements: typeDefinition, declaration,
// documentHighlight, prepareRename, foldingRange, selectionRange,
// rangeFormatting, documentLink, textDocument/completion, and
// completionItem/resolve.
func (s *Server) registerNavHandlers() {
	s.rpc.Handle(protocol.MethodTextDocumentTypeDefinition, rpc.Background, s.forDocument(protocol.MethodTextDocumentTypeDefinition, overUnsaved((*Server).handleTypeDefinition)))
	s.rpc.Handle(protocol.MethodTextDocumentDeclaration, rpc.Background, s.forDocument(protocol.MethodTextDocumentDeclaration, overUnsaved((*Server).handleDeclaration)))
	s.rpc.Handle(protocol.MethodTextDocumentDocumentHighlight, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentDocumentHighlight, (*Server).handleDocumentHighlight))
	s.rpc.Handle(protocol.MethodTextDocumentPrepareRename, rpc.Background, s.forDocument(protocol.MethodTextDocumentPrepareRename, (*Server).handlePrepareRename))
	s.rpc.Handle(protocol.MethodTextDocumentFoldingRange, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentFoldingRange, (*Server).handleFoldingRange))
	s.rpc.Handle(protocol.MethodTextDocumentSelectionRange, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentSelectionRange, (*Server).handleSelectionRange))
	s.rpc.Handle(protocol.MethodTextDocumentRangeFormatting, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentRangeFormatting, (*Server).handleDocumentRangeFormatting))
	s.rpc.Handle(protocol.MethodTextDocumentDocumentLink, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentDocumentLink, (*Server).handleDocumentLink))
	s.rpc.Handle(protocol.MethodCompletionItemResolve, rpc.Interactive, s.routed((*Server).handleCompletionResolve))

	// handleCompletionWithData wraps handleCompletion, embedding enough Data
	// in each item for completionItem/resolve (registered just above) to
	// fill in Documentation lazily instead of eagerly for every candidate
	// (see internal/langfeat.ResolveCompletionDoc). It is the sole
	// registration for textDocument/completion; handleCompletion itself is
	// not registered directly.
	s.rpc.Handle(protocol.MethodTextDocumentCompletion, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentCompletion, (*Server).handleCompletionWithData))
}

// handleTypeDefinition answers textDocument/typeDefinition: the declaration
// of the named type of the identifier at the cursor.
func (s *Server) handleTypeDefinition(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.TypeDefinitionParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	var (
		result    any
		answerErr error
	)
	if err := s.untilKnown(ctx, func() (unknown bool) {
		result, unknown, answerErr = s.typeDefinition(ctx, &p)
		return unknown
	}); err != nil {
		return nil, err
	}
	return result, answerErr
}

// typeDefinition answers p from what is known now; unknown reports that it
// finds nothing for want of the index.
func (s *Server) typeDefinition(ctx context.Context, p *protocol.TypeDefinitionParams) (result any, unknown bool, err error) {
	cf := s.identifierInFile(ctx, p.TextDocument.URI, p.Position)
	if !cf.ok {
		return protocol.LocationSlice(nil), false, nil
	}
	infos, err := langfeat.TypeDefinitions(cf.cp, cf.path, cf.offset)
	if err != nil {
		s.logger.Printf("server: type definition %s: %v", cf.path, err)
		return protocol.LocationSlice(nil), false, nil
	}
	if len(infos) == 0 {
		return protocol.LocationSlice(nil), cf.cp.Partial() && langfeat.OnIdentifier(cf.cp, cf.path, cf.offset), nil
	}
	var all protocol.LocationSlice
	for i := range infos {
		locs, err := s.typeDefinitionAt(ctx, &infos[i])
		if err != nil {
			// The one error is that only the index can answer.
			return nil, true, err
		}
		all = append(all, locs...)
	}
	return all, false, nil
}

// typeDefinitionAt returns the location of the declaration info describes.
func (s *Server) typeDefinitionAt(ctx context.Context, info *langfeat.TypeDefInfo) (protocol.LocationSlice, error) {
	if info.SameFile != "" {
		return s.typeDefinitionSameFile(info)
	}
	if info.Builtin != nil {
		return s.typeDefinitionBuiltin(info.Builtin)
	}
	return s.typeDefinitionCrossPackage(ctx, info)
}

// typeDefinitionBuiltin converts a predeclared named type's BuiltinDefInfo
// (TypeDefInfo.Builtin, langfeat.TypeDefinitions' resolution for e.g.
// error or int) into an LSP location in builtin.go, reusing
// builtinDefLocation -- the same conversion handleDefinition's own
// builtinDefinition fallback uses (handlers_xref.go).
func (s *Server) typeDefinitionBuiltin(info *langfeat.BuiltinDefInfo) (protocol.LocationSlice, error) {
	loc, ok := builtinDefLocation(s.logger, info)
	if !ok {
		return protocol.LocationSlice(nil), nil
	}
	pl, ok := s.lspLocation(loc)
	if !ok {
		return protocol.LocationSlice(nil), nil
	}
	return protocol.LocationSlice{pl}, nil
}

// typeDefinitionSameFile converts a same-package TypeDefInfo (byte offsets
// against info.SameFile's own current buffer) into an LSP location.
func (s *Server) typeDefinitionSameFile(info *langfeat.TypeDefInfo) (protocol.LocationSlice, error) {
	text, err := s.overlay.ReadFile(info.SameFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.logger.Printf("server: type definition read %s: %v", info.SameFile, err)
		}
		return protocol.LocationSlice(nil), nil
	}
	rng, ok := offsetRangeToLSP(text, info.Range.StartOffset, info.Range.EndOffset)
	if !ok {
		return protocol.LocationSlice(nil), nil
	}
	return protocol.LocationSlice{{URI: uri.File(info.SameFile), Range: rng}}, nil
}

// typeDefinitionCrossPackage resolves a cross-package TypeDefInfo through
// the on-disk facts index, falling back to dependencyTypeDeclaration when
// the index has no answer — the facts index only ever covers root
// (workspace) packages (internal/index/scheduler.go's doc), so a type
// declared in the standard library or a module dependency always misses
// there. Before dependencyTypeDeclaration existed, that miss was a silent
// early return (PR #30's report); this now mirrors definitionFallback's
// identical resolver-then-depProvider chain for plain "Go to Definition".
//
// A root-package target waits for an index being built. With none to wait for
// (resolverOrWarn's ok=false), it is reported via indexUnavailableError instead
// of an empty result, matching references/implementation/rename:
// dependencyTypeDeclaration always declines a root package too (see its own
// doc), so without this distinction such a target would silently look
// identical to one that genuinely has no declaration — PR #30's regression
// recurring in this handler's own cross-package chain.
func (s *Server) typeDefinitionCrossPackage(ctx context.Context, info *langfeat.TypeDefInfo) (protocol.LocationSlice, error) {
	resolver, resolverOK := s.declaringResolver(ctx, info.PkgPath)
	if resolverOK {
		if loc, ok := resolver.TypeDeclaration(ctx, info.PkgPath, info.ObjPath); ok {
			if pl, ok := s.lspLocation(loc); ok {
				return protocol.LocationSlice{pl}, nil
			}
		}
	}
	if pl, ok := s.dependencyTypeDeclaration(ctx, info); ok {
		return protocol.LocationSlice{pl}, nil
	}
	if !resolverOK && s.isRootPackage(info.PkgPath) {
		return nil, s.indexUnavailableError(ctx, "type definition")
	}
	return protocol.LocationSlice(nil), nil
}

// isRootPackage reports whether pkgPath names a workspace root package, per
// the current workspace snapshot. dependencyTypeDeclaration/
// dependencyFuncDeclaration already decline to answer for a root package
// (see their own doc), for a reason unrelated to index readiness, so their
// own false return alone cannot tell "the facts index has nothing for this
// identifier" apart from "the facts index is the only possible source for
// this identifier and is not ready yet" — callers that need that
// distinction (typeDefinitionCrossPackage, crossPackageFuncLocation) check
// this directly alongside resolverOrWarn's own ok.
func (s *Server) isRootPackage(pkgPath string) bool {
	ws := s.workspace()
	if ws == nil {
		return false
	}
	pkg, ok := ws.snap.Packages[pkgPath]
	return ok && pkg.Root
}

// dependencyTypeDeclaration is typeDefinitionCrossPackage's fallback for a
// type declared in a standard library or module dependency package:
// resolved through ws.depProvider (internal/depcheck), exact to the column
// and able to see unexported dependency types, mirroring
// dependencyDefinition's identical mechanism for plain "Go to Definition"
// (see its doc, including the same root-package exclusion below and why it
// exists).
func (s *Server) dependencyTypeDeclaration(ctx context.Context, info *langfeat.TypeDefInfo) (protocol.Location, bool) {
	ws := s.workspace()
	if ws == nil {
		return protocol.Location{}, false
	}
	if pkg, ok := ws.snap.Packages[info.PkgPath]; ok && pkg.Root {
		return protocol.Location{}, false
	}
	id, fset, err := ws.depProvider.DeclAt(ctx, info.PkgPath, info.ObjPath)
	if err != nil {
		s.logger.Printf("server: dependency type declaration %s#%s: %v", info.PkgPath, info.ObjPath, err)
		return protocol.Location{}, false
	}
	start := fset.Position(id.Pos())
	end := fset.Position(id.End())
	if _, err := os.Stat(start.Filename); err != nil {
		s.logger.Printf("server: dependency type declaration %s#%s: declaration source %s: %v", info.PkgPath, info.ObjPath, start.Filename, err)
		return protocol.Location{}, false
	}
	if start.Line <= 0 || int64(start.Line) > math.MaxUint32 ||
		start.Column <= 0 || int64(start.Column) > math.MaxUint32 ||
		end.Column <= 0 || int64(end.Column) > math.MaxUint32 {
		return protocol.Location{}, false
	}
	loc := xref.Location{File: start.Filename, Line: uint32(start.Line), Col: uint32(start.Column), EndCol: uint32(end.Column)}
	return s.lspLocation(loc)
}

// handleDeclaration answers textDocument/declaration. Go has no separate
// notion of "declaration" versus "definition" (unlike, say, a C header/
// source split), so this is definition under another name: declaration and
// definition requests carry an identical JSON shape (a TextDocumentPosition
// plus progress/partial-result options), so the raw params pass straight
// through to handleDefinition.
func (s *Server) handleDeclaration(ctx context.Context, params json.RawMessage) (any, error) {
	return s.handleDefinition(ctx, params)
}

// handleDocumentHighlight answers textDocument/documentHighlight with what
// langfeat.DocumentHighlight relates to the cursor within the same file.
func (s *Server) handleDocumentHighlight(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.DocumentHighlightParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	cf := s.identifierInFile(ctx, p.TextDocument.URI, p.Position)
	if !cf.ok {
		return []protocol.DocumentHighlight{}, nil
	}
	hs, err := langfeat.DocumentHighlight(cf.cp, cf.path, cf.offset,
		langfeat.WithFieldDeclarations(s.declarationFinder(ctx)))
	if err != nil {
		s.logger.Printf("server: document highlight %s: %v", cf.path, err)
		return []protocol.DocumentHighlight{}, nil
	}
	out := make([]protocol.DocumentHighlight, 0, len(hs))
	for _, h := range hs {
		rng, ok := offsetRangeToLSP(cf.text, h.Range.StartOffset, h.Range.EndOffset)
		if !ok {
			continue
		}
		out = append(out, protocol.DocumentHighlight{Range: rng, Kind: documentHighlightKind(h.Kind)})
	}
	return out, nil
}

func documentHighlightKind(k langfeat.HighlightKind) protocol.DocumentHighlightKind {
	switch k {
	case langfeat.HighlightWrite:
		return protocol.DocumentHighlightKindWrite
	case langfeat.HighlightText:
		return protocol.DocumentHighlightKindText
	}
	return protocol.DocumentHighlightKindRead
}

// handleFoldingRange answers textDocument/foldingRange.
func (s *Server) handleFoldingRange(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.FoldingRangeParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return []protocol.FoldingRange{}, nil //nolint:nilerr // a document that cannot be read has nothing to fold
	}
	from := answerSource{text: text}
	if kept, ok := s.answers.load(path, answerFoldingRanges, &from); ok {
		return kept, nil
	}
	cp, errs := parseSource(path, text)
	// As gopls: a file that does not parse gets no ranges, since those of a
	// partial syntax tree hide the wrong lines.
	if cp == nil || errs != nil {
		return []protocol.FoldingRange{}, nil //nolint:nilerr // the syntax errors are the answer: no ranges
	}
	var opts []langfeat.FoldingOption
	if s.primary().foldLinesOnly.Load() {
		opts = append(opts, langfeat.LineFoldingOnly())
	}
	frs, err := langfeat.FoldingRanges(cp, path, opts...)
	if err != nil {
		s.logger.Printf("server: folding ranges %s: %v", path, err)
		return []protocol.FoldingRange{}, nil
	}
	out := foldingRanges(text, frs)
	s.answers.store(path, answerFoldingRanges, &keptAnswer{from: from, result: out, size: foldingRangeBytes * len(out)}, s.overlay.IsOpen)
	return out, nil
}

// foldingRanges converts frs, found in text, to the protocol's.
func foldingRanges(text []byte, frs []langfeat.FoldingRangeInfo) []protocol.FoldingRange {
	out := make([]protocol.FoldingRange, 0, len(frs))
	// The characters the ranges point at, in one allocation.
	chars := make([]uint32, 2*len(frs))
	positions := overlay.NewUTF16PositionConverter(text)
	for i, fr := range frs {
		rng, ok := positions.Range(fr.Range.StartOffset, fr.Range.EndOffset)
		if !ok {
			continue
		}
		chars[2*i], chars[2*i+1] = rng.Start.Character, rng.End.Character
		out = append(out, protocol.FoldingRange{
			StartLine: rng.Start.Line, StartCharacter: &chars[2*i],
			EndLine: rng.End.Line, EndCharacter: &chars[2*i+1],
			Kind: foldingRangeKind(fr.Kind),
		})
	}
	return out
}

// foldingRangeBytes is about what one kept folding range holds.
const foldingRangeBytes = 80

func foldingRangeKind(k langfeat.FoldingKind) protocol.FoldingRangeKind {
	switch k {
	case langfeat.FoldComment:
		return protocol.FoldingRangeKindComment
	case langfeat.FoldImports:
		return protocol.FoldingRangeKindImports
	default:
		return ""
	}
}

// handleSelectionRange answers textDocument/selectionRange.
func (s *Server) handleSelectionRange(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.SelectionRangeParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	cp, text, ok := s.parsedPackage(path)
	if !ok {
		return []protocol.SelectionRange{}, nil
	}
	out := make([]protocol.SelectionRange, len(p.Positions))
	for i, pos := range p.Positions {
		out[i] = s.selectionRangeAt(cp, path, text, pos)
	}
	return out, nil
}

// selectionRangeAt builds the innermost-to-outermost SelectionRange chain
// for pos, falling back to a zero-width range at pos if nothing resolves
// (the LSP response must have one entry per requested position).
func (s *Server) selectionRangeAt(cp *check.CheckedPackage, path string, text []byte, pos protocol.Position) protocol.SelectionRange {
	fallback := protocol.SelectionRange{Range: protocol.Range{Start: pos, End: pos}}
	offset, ok := byteOffsetForPosition(text, pos)
	if !ok {
		return fallback
	}
	ranges, err := langfeat.SelectionRanges(cp, path, offset)
	if err != nil {
		s.logger.Printf("server: selection ranges %s: %v", path, err)
		return fallback
	}
	if len(ranges) == 0 {
		return fallback
	}
	var node *protocol.SelectionRange
	for i := len(ranges) - 1; i >= 0; i-- {
		rng, ok := offsetRangeToLSP(text, ranges[i].StartOffset, ranges[i].EndOffset)
		if !ok {
			s.logger.Printf("server: selection range %s: range [%d,%d) outside current buffer", path, ranges[i].StartOffset, ranges[i].EndOffset)
			continue
		}
		node = &protocol.SelectionRange{Range: rng, Parent: node}
	}
	if node == nil {
		return fallback
	}
	return *node
}

// handleDocumentRangeFormatting answers textDocument/rangeFormatting: gofmt
// applied to the whole file, with only the hunk of the resulting diff that
// overlaps the requested range returned as an edit.
func (s *Server) handleDocumentRangeFormatting(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.DocumentRangeFormattingParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil, err
	}
	formatted, err := langfeat.Format(text)
	if err != nil {
		// A file with syntax errors cannot be formatted; report no edits
		// rather than failing the request (mirrors handleFormatting).
		s.logger.Printf("server: range format %s: %v", path, err)
		return []protocol.TextEdit{}, nil
	}
	edits := rangeFormatEdits(text, formatted, p.Range)
	if edits == nil {
		return []protocol.TextEdit{}, nil
	}
	return edits, nil
}

// rangeFormatEdits computes gofmt's change to text as the minimal set of
// line-granularity edits (see internal/diff, which computes them via Myers'
// shortest-edit-script algorithm on the already-gofmt'd text), then keeps
// only the edits whose range overlaps rng. Each returned edit's NewText is
// an exact substring of formatted, so it is what gofmt already produced for
// that region in place — never a fragment reformatted in isolation, which
// could lose indentation context and no longer match gofmt's own output.
// This also means a hunk for an unrelated, independently-misformatted
// region elsewhere in the file is never returned alongside one that
// overlaps rng, matching gopls's per-hunk-confined
// textDocument/rangeFormatting. Returns nil if text is already formatted or
// no hunk overlaps rng.
func rangeFormatEdits(text, formatted []byte, rng protocol.Range) []protocol.TextEdit {
	var out []protocol.TextEdit
	for _, e := range diff.Lines(text, formatted) {
		startPos, ok1 := overlay.UTF16PositionForByteOffset(text, e.Start)
		endPos, ok2 := overlay.UTF16PositionForByteOffset(text, e.End)
		if !ok1 || !ok2 {
			continue
		}
		editRange := protocol.Range{Start: startPos, End: endPos}
		if !rangesOverlap(editRange, rng) {
			continue
		}
		out = append(out, protocol.TextEdit{Range: editRange, NewText: e.New})
	}
	return out
}

func rangesOverlap(a, b protocol.Range) bool {
	return !positionBefore(a.End, b.Start) && !positionBefore(b.End, a.Start)
}

func positionBefore(a, b protocol.Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Character < b.Character
}

// handleDocumentLink answers textDocument/documentLink: each import path
// links to either a local workspace file or a pkg.go.dev page, unless
// GOPRIVATE covers it, and the URLs of strings and comments to themselves.
func (s *Server) handleDocumentLink(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.DocumentLinkParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	cp, text, ok := s.parsedPackage(path)
	if !ok {
		return []protocol.DocumentLink{}, nil
	}
	imports, err := langfeat.ImportLinks(cp, path)
	if err != nil {
		s.logger.Printf("server: document links %s: %v", path, err)
		return []protocol.DocumentLink{}, nil
	}
	urls := s.urlLinks(cp, path, text)
	out := make([]protocol.DocumentLink, 0, len(imports)+len(urls))
	if ws := s.workspace(); ws != nil {
		conv := overlay.NewUTF16PositionConverter(text)
		for _, l := range imports {
			if s.isPrivate(l.PkgPath) {
				continue
			}
			if target, ok := documentLinkTarget(ws, l.PkgPath); ok {
				out = appendDocumentLink(out, conv, l.Range, target)
			}
		}
	}
	return append(out, urls...), nil
}

// documentLinkBytes is about what one kept document link holds.
const documentLinkBytes = 160

// urlLinks returns the links of the URLs written in path, whose content is
// text. Finding them is the costly part of the document links and depends on
// the text alone, so they are kept. The result must not be changed.
func (s *Server) urlLinks(cp *check.CheckedPackage, path string, text []byte) []protocol.DocumentLink {
	from := answerSource{text: text}
	if kept, ok := s.answers.load(path, answerURLLinks, &from); ok {
		if out, ok := kept.([]protocol.DocumentLink); ok {
			return out
		}
	}
	urls, err := langfeat.URLLinks(cp, path)
	if err != nil {
		s.logger.Printf("server: document links %s: %v", path, err)
		return nil
	}
	conv := overlay.NewUTF16PositionConverter(text)
	out := make([]protocol.DocumentLink, 0, len(urls))
	for _, l := range urls {
		out = appendDocumentLink(out, conv, l.Range, uri.URI(l.Target))
	}
	s.answers.store(path, answerURLLinks, &keptAnswer{from: from, result: out, size: documentLinkBytes * len(out)}, s.overlay.IsOpen)
	return out
}

// appendDocumentLink appends the link from r to target, unless r is not in
// the text conv reads.
func appendDocumentLink(out []protocol.DocumentLink, conv *overlay.UTF16PositionConverter, r langfeat.Range, target uri.URI) []protocol.DocumentLink {
	rng, ok := conv.Range(r.StartOffset, r.EndOffset)
	if !ok {
		return out
	}
	return append(out, protocol.DocumentLink{Range: rng, Target: &target})
}

// documentLinkTarget resolves pkgPath to a link target: a local workspace
// file (its first Go file) if pkgPath's directory is inside ws.root,
// otherwise its pkg.go.dev page. "Inside" is a real path-component
// containment check (filepath.Rel), not a string prefix: a naive
// strings.HasPrefix(pkg.Dir, ws.root) would also match a sibling directory
// that merely shares ws.root as a string prefix (e.g. ws.root "/proj" and
// pkg.Dir "/proj-archive/pkg"), wrongly linking to a file:// URI for a
// package outside the workspace entirely. Mirrors the identical containment
// check in internal/xref/paths.go and internal/index/paths.go.
func documentLinkTarget(ws *workspace, pkgPath string) (uri.URI, bool) {
	pkg, ok := ws.snap.Package(pkgPath)
	if !ok {
		return "", false
	}
	rel, err := filepath.Rel(ws.root, pkg.Dir)
	inside := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	if inside {
		if len(pkg.GoFiles) == 0 {
			return "", false
		}
		return uri.File(pkg.GoFiles[0]), true
	}
	return uri.URI("https://pkg.go.dev/" + versionedPath(pkgPath, filepath.ToSlash(pkg.Dir))), true
}

// handleCompletionWithData wraps handleCompletion, embedding a
// langfeat.CompletionDocKey in each item's Data field so a later
// completionItem/resolve request can fill in Documentation without every
// completion response having to resolve it eagerly.
func (s *Server) handleCompletionWithData(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.CompletionParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	// A file without a package clause has nothing to type-check.
	if items := s.packageClauseItems(&p); items != nil {
		return protocol.CompletionItemSlice(items), nil
	}
	result, err := s.handleCompletion(ctx, params)
	if err != nil {
		return result, err
	}
	var items []protocol.CompletionItem
	switch r := result.(type) {
	case protocol.CompletionItemSlice:
		items = r
	case *protocol.CompletionList:
		items = r.Items
	}
	if len(items) == 0 {
		return result, nil
	}
	// Only the file's text is read, which the check that answered the
	// completion holds.
	cf := s.checkedFileFrom(ctx, p.TextDocument.URI, p.Position, s.resolveFile)
	if !cf.ok {
		return result, nil
	}
	for i := range items {
		key := langfeat.CompletionDocKey{File: cf.path, Offset: cf.offset, Label: items[i].Label}
		b, merr := json.Marshal(key)
		if merr != nil {
			continue
		}
		items[i].Data = protocol.LSPAny(b)
	}
	return result, nil
}

// handleCompletionResolve answers completionItem/resolve: fills in
// Documentation for an item previously returned by handleCompletionWithData.
func (s *Server) handleCompletionResolve(ctx context.Context, params json.RawMessage) (any, error) {
	var item protocol.CompletionItem
	if err := protocol.Unmarshal(params, &item); err != nil {
		return nil, err
	}
	if len(item.Data) == 0 {
		return &item, nil
	}
	var key langfeat.CompletionDocKey
	if err := json.Unmarshal(item.Data, &key); err != nil {
		s.logger.Printf("server: completion resolve data: %v", err)
		return &item, nil
	}
	ws := s.workspace()
	if ws == nil {
		return &item, nil
	}
	cp, err := s.resolveFile(ctx, ws, key.File)
	if err != nil {
		s.logger.Printf("server: completion resolve %s: %v", key.File, err)
		return &item, nil
	}
	info, err := langfeat.ResolveCompletionDoc(cp, s.overlay, key)
	if err != nil {
		s.logger.Printf("server: completion resolve doc %s: %v", key.File, err)
		return &item, nil
	}
	if info == nil {
		return &item, nil
	}
	var doc string
	if info.UnimportedSelector != "" {
		doc = s.unimportedCompletionDoc(ctx, ws, cp.PkgPath(), info.UnimportedSelector, key.Label)
	} else {
		doc = s.completionDoc(ctx, info)
	}
	if doc != "" {
		item.Documentation = s.completionDocumentation(doc)
	}
	return &item, nil
}

// completionDoc resolves info's doc comment: info.Doc directly if it is
// already the answer (a same-package candidate), otherwise crossPackageDoc
// for a cross-package one (a workspace facts-index lookup for a root
// package, internal/depcheck for a standard library/module dependency —
// see its doc; handleHover shares the identical fallback for the same
// reason).
func (s *Server) completionDoc(ctx context.Context, info *langfeat.CompletionDocInfo) string {
	if info.Doc != "" {
		return info.Doc
	}
	if info.PkgPath == "" {
		return ""
	}
	return s.crossPackageDoc(ctx, info.PkgPath, info.ObjPath)
}

// unimportedCompletionDoc resolves the doc comment for label, an exported
// member of whichever graph-known package named selector the completionItem/
// resolve request's original candidate actually came from (see
// langfeat.CompletionDocInfo.UnimportedSelector's doc): ResolveCompletionDoc
// itself has no graph access to redo appendUnimportedCompletions's own
// package-name-to-import-path lookup, so this repeats it here, trying each
// candidate package sharing selector's declared name (ws.depProvider parses
// from source, the same doc-capable path crossPackageDoc already uses for
// an already-imported dependency) and stopping at the first whose scope
// actually declares label.
func (s *Server) unimportedCompletionDoc(ctx context.Context, ws *workspace, ownPath, selector, label string) string {
	var errs []string
	for _, path := range ws.pkgNameIndex[selector] {
		if path == ownPath {
			continue
		}
		candidate, err := ws.depProvider.Package(ctx, path)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		obj := candidate.Types().Scope().Lookup(label)
		if obj == nil || !obj.Exported() {
			continue
		}
		objPath, err := typecheck.ObjectPath(depcheck.OriginObject(obj))
		if err != nil {
			continue
		}
		if doc := s.crossPackageDoc(ctx, path, string(objPath)); doc != "" {
			return doc
		}
	}
	// Logged only once every same-named candidate has been tried and none
	// produced a result, mirroring unimportedMemberItems's identical
	// precedent (handlers_completion_unimported.go): several packages
	// sharing selector's declared name, with only one actually usable here,
	// is the ordinary case and stays silent.
	// A package the import graph lacks was offered from its source.
	if doc := s.unimportedStdDoc(ctx, ws, selector, label); doc != "" {
		return doc
	}
	if len(errs) > 0 {
		s.logger.Printf("server: unimported completion doc for %s.%s: %d candidate package(s) failed to parse: %s",
			selector, label, len(errs), strings.Join(errs, "; "))
	}
	return ""
}
