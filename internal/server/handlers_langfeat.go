package server

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"path/filepath"
	"strings"
	"weak"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/diff"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// resolveCheckedPackage resolves path's CheckedPackage, routing the request
// to ws.depProvider's full-body pipeline (internal/depcheck) instead of
// ws.engine's own pipeline (internal/check) whenever path's directory
// belongs to a graph-known NON-workspace package — GOROOT or a module-cache
// dependency reached by a jump and then opened directly (see
// workspace.nonWorkspacePackageForFile). This is every ws.engine.Get call
// site's entry point except SetFocus/Invalidate (which track edit/recheck
// bookkeeping ws.engine alone owns, not a per-request read): before this,
// such a file was still checked through Engine's own export-data-import
// pipeline, giving it a *types.Package identity independent of what
// DependencyDefinition's jump-target resolution (ws.depProvider) produced
// for the very same package — "wrong identity, degraded imports" for any
// feature invoked a second time from inside the file Definition just
// jumped to. Routing both through the same ws.depProvider unifies that
// identity and gives dependency-internal navigation the same exact
// positions and unexported visibility DependencyDefinition already has.
// ws.engine's own pipeline remains the answer for a directory the graph
// knows nothing about (testdata/, a standalone script) and for every
// workspace file, exactly as before.
func (s *Server) resolveCheckedPackage(ctx context.Context, ws *workspace, path string) (*check.CheckedPackage, error) {
	pkgPath, ok := ws.nonWorkspacePackageForFile(path)
	if !ok {
		phaseTimerFrom(ctx).enter("engine.Get")
		return ws.engine.Get(ctx, path)
	}
	phaseTimerFrom(ctx).enter("depcheck.check")
	dcp, err := ws.depProvider.PackageWithBodies(ctx, pkgPath)
	if err != nil {
		return nil, err
	}
	return s.checkedPackageFromDep(ws, dcp), nil
}

// packageResolver returns the check of path a request is answered from.
type packageResolver func(ctx context.Context, ws *workspace, path string) (*check.CheckedPackage, error)

// resolveFile is resolveCheckedPackage for a request that reads only what is
// known about path itself and the declarations around it, which in a large
// package is known long before the whole check completes.
func (s *Server) resolveFile(ctx context.Context, ws *workspace, path string) (*check.CheckedPackage, error) {
	if _, ok := ws.nonWorkspacePackageForFile(path); ok {
		return s.resolveCheckedPackage(ctx, ws, path)
	}
	phaseTimerFrom(ctx).enter("engine.GetFile")
	return ws.engine.GetFile(ctx, path)
}

// resolveRanked is resolveFile for completion, which also ranks by what the
// rest of the package refers to.
func (s *Server) resolveRanked(ctx context.Context, ws *workspace, path string) (*check.CheckedPackage, error) {
	if _, ok := ws.nonWorkspacePackageForFile(path); ok {
		return s.resolveCheckedPackage(ctx, ws, path)
	}
	phaseTimerFrom(ctx).enter("engine.GetRanked")
	return ws.engine.GetRanked(ctx, path)
}

// parsedPackage returns path parsed on its own, as a CheckedPackage without
// a package or type information, and its text.
//
// It is for requests that read only syntax: type-checking the package for
// them would make each as slow as the check, and they need no workspace.
func (s *Server) parsedPackage(path string) (*check.CheckedPackage, []byte, bool) {
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil, nil, false
	}
	cp, ok := parsedSource(path, text)
	return cp, text, ok
}

// parsedSource is parsedPackage for text already read as path's content.
func parsedSource(path string, text []byte) (*check.CheckedPackage, bool) {
	// A syntax error still yields a partial AST, which the check also uses.
	cp, _ := parseSource(path, text)
	return cp, cp != nil
}

// parseSource is parsedSource with the syntax errors of text. The package is
// nil if nothing of text parsed.
func parseSource(path string, text []byte) (*check.CheckedPackage, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, text, parser.ParseComments|parser.AllErrors|parser.SkipObjectResolution)
	if f == nil {
		return nil, err
	}
	return check.FromSource("", filepath.Dir(path), fset, []*ast.File{f}, nil, nil, map[string][]byte{path: text}), err
}

// checkedPackageFromDep adapts a depcheck.CheckedPackage — already
// source-type-checked with full function bodies (see
// depcheck.Provider.PackageWithBodies) — into a *check.CheckedPackage (see
// check.FromSource) so every existing langfeat consumer works unchanged
// regardless of which pipeline produced it. Each file's exact source bytes
// are read through the overlay (not cached by depcheck itself) so an
// unsaved edit to an open dependency file is still reflected, matching
// ws.engine's own FileText contract.
func (s *Server) checkedPackageFromDep(ws *workspace, dcp *depcheck.CheckedPackage) *check.CheckedPackage {
	fset := ws.depProvider.FileSet()
	files := dcp.Files()
	texts := make(map[string][]byte, len(files))
	for _, f := range files {
		tf := fset.File(f.Pos())
		if tf == nil {
			continue
		}
		name := tf.Name()
		if _, seen := texts[name]; seen {
			continue
		}
		text, err := s.overlay.ReadFile(name)
		if err != nil {
			s.logger.Printf("server: read dependency file %s: %v", name, err)
			continue
		}
		texts[name] = text
	}
	return check.FromSource(dcp.PkgPath(), dcp.Dir(), fset, files, dcp.Types(), dcp.Info(), texts)
}

// checkedFileResult is checkedFile's result: the package's CheckedPackage,
// the exact buffer content it was checked against, and the query's byte
// offset into it. Ok is false when the workspace is not loaded yet, path
// is not part of a known package at all (e.g. a testdata fixture, or a
// brand-new unsaved file the graph hasn't picked up yet — see
// check.Engine.Get), or pos does not resolve to a valid offset in Text —
// all "no result", not request failures. A position inside an external
// "_test" package file resolves correctly here: ws.engine.Get routes
// through check.Engine's own file-to-package resolution
// (check.GraphSource.PackageForFile), which recognizes such a file and
// type-checks it as its own distinct unit rather than reporting it unknown.
type checkedFileResult struct {
	cp     *check.CheckedPackage
	path   string
	text   []byte
	offset int
	ok     bool
}

// checkedFile resolves an LSP TextDocumentPositionParams-style request to a
// checkedFileResult. Text and Offset are derived from cp.FileText, the
// exact content ws.engine.Get type-checked against, rather than a separate
// later overlay read: a concurrent edit landing between the two could
// otherwise leave Offset computed against different content than what cp
// was built from. A "path is not part of a known package" error from
// ws.engine.Get is logged and reported as an ordinary !ok "no result"
// instead (the client already renders that as "nothing here,"
// matching how handleCompletionResolve treats the identical Engine.Get
// failure).
//
// Resolving ws through waitWorkspace, not workspace() directly, means every
// caller of this — hover, completion, signature help, and
// textDocument/definition's index-unavailable fallback — blocks briefly
// (bounded by ctx) rather than answering empty outright when the workspace
// has not finished its async initial load yet (see handleInitialize's
// doc): a query landing in that window still gets a real answer once the
// load completes, instead of only ever seeing "nothing here" for the
// window's whole duration.
func (s *Server) checkedFile(ctx context.Context, u uri.URI, pos protocol.Position) checkedFileResult {
	return s.checkedFileFrom(ctx, u, pos, s.resolveCheckedPackage)
}

// checkedFileFrom is checkedFile with the check taken from resolve.
func (s *Server) checkedFileFrom(ctx context.Context, u uri.URI, pos protocol.Position, resolve packageResolver) checkedFileResult {
	path := u.FsPath()
	ws := s.waitWorkspace(ctx)
	if ws == nil {
		return checkedFileResult{path: path}
	}
	cp, err := resolve(ctx, ws, path)
	if err != nil {
		s.logger.Printf("server: checked package for %s: %v", path, err)
		return checkedFileResult{path: path}
	}
	text, ok := cp.FileText(path)
	if !ok {
		return checkedFileResult{path: path}
	}
	offset, ok := byteOffsetForPosition(text, pos)
	return checkedFileResult{cp: cp, path: path, text: text, offset: offset, ok: ok}
}

func (s *Server) handleHover(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.HoverParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	var hover *protocol.Hover
	err := s.untilKnown(ctx, func() (unknown bool) {
		hover, unknown = s.hover(ctx, &p)
		return unknown
	})
	if err != nil || hover == nil {
		return nil, err
	}
	return hover, nil
}

// hover answers p from what is known now, nil for nothing to show; unknown
// reports that the answer lacks what only the index can tell.
func (s *Server) hover(ctx context.Context, p *protocol.HoverParams) (hover *protocol.Hover, unknown bool) {
	cf := s.identifierInFile(ctx, p.TextDocument.URI, p.Position)
	if !cf.ok {
		return nil, false
	}
	find := s.declarationFinder(ctx)
	opts := []langfeat.HoverOption{langfeat.WithDeclarations(find)}
	if ws := s.workspace(); ws != nil {
		opts = append(opts, langfeat.WithArch(ws.snap.BuildContext().GOARCH))
	}
	info, err := langfeat.Hover(cf.cp, cf.path, cf.offset, opts...)
	if err != nil {
		s.logger.Printf("server: hover %s: %v", cf.path, err)
		return nil, false
	}
	if info == nil {
		name, ok := s.docLinkAt(ctx, cf)
		switch {
		case !ok:
			return nil, cf.cp.Partial() && langfeat.OnIdentifier(cf.cp, cf.path, cf.offset)
		case !name.predeclared():
			return s.hoverLinked(ctx, cf, name)
		}
		info = langfeat.HoverPredeclared(cf.cp, name.scope.file, name.obj, opts...)
		info.Range = name.at
	}
	if cf.cp.Partial() && info.Unknown() {
		return nil, true
	}
	rng, ok := offsetRangeToLSP(cf.text, info.Range.StartOffset, info.Range.EndOffset)
	if !ok {
		return nil, false
	}
	style := s.hoverStyle()
	value := s.hoverContent(ctx, cf.cp, info, find, style)
	if value == "" {
		return nil, false
	}
	kind := protocol.MarkupKindMarkdown
	if style.plaintext {
		kind = protocol.MarkupKindPlainText
	}
	return &protocol.Hover{
		Contents: &protocol.MarkupContent{Kind: kind, Value: value},
		Range:    &rng,
	}, false
}

// hoverLinked answers hover on the doc link name of cf with the hover on the
// declaration it leads to, as gopls does.
func (s *Server) hoverLinked(ctx context.Context, cf checkedFileResult, name docLinkName) (hover *protocol.Hover, unknown bool) {
	loc, ok := name.declaration()
	if !ok {
		return nil, false
	}
	target, ok := s.lspLocation(loc)
	if !ok {
		return nil, false
	}
	rng, ok := offsetRangeToLSP(cf.text, name.at.StartOffset, name.at.EndOffset)
	if !ok {
		return nil, false
	}
	hover, unknown = s.hover(ctx, &protocol.HoverParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: target.URI},
		Position:     target.Range.Start,
	}})
	if hover != nil {
		hover.Range = &rng
	}
	return hover, unknown
}

// hoverContent gathers what info does not carry and writes the hover.
func (s *Server) hoverContent(ctx context.Context, cp *check.CheckedPackage, info *langfeat.HoverInfo, find func(types.Object) (langfeat.Declaration, bool), style hoverStyle) string {
	text := hoverText{info: info, since: sinceLine(info.Link), link: s.linkURL(info.Link, style)}
	switch obj := info.Object.(type) {
	case *types.PkgName:
		// gopls documents nothing about unsafe under its name.
		if obj.Imported() != types.Unsafe {
			info.Doc, _, _ = s.packageDoc(obj.Imported().Path())
		}
	case nil:
		if info.PackageClause {
			text.module = s.moduleLines(cp)
		}
	default:
		// An object whose source cannot be read may still have its doc
		// comment on record.
		if info.PkgPath != "" && !info.Declared {
			info.Doc = s.crossPackageDoc(ctx, info.PkgPath, info.ObjPath)
		}
	}
	if info.Doc != "" {
		text.scope = s.docScopeOf(ctx, cp, info, find, style)
	}
	return text.write(style)
}

// crossPackageDoc resolves the doc comment for the object identified by
// (pkgPath, objPath) declared OUTSIDE the queried package: through the
// workspace facts index if pkgPath is a root (workspace) package and there is
// one, otherwise through ws.depProvider (internal/depcheck), which parses the
// package's own source with comments — gopls's own hover content for a
// dependency symbol (see depcheck.Provider.DocAt's doc). Shared by
// handleHover and handleCompletionResolve (completionDoc), the two consumers
// that show a cross-package object's doc comment.
func (s *Server) crossPackageDoc(ctx context.Context, pkgPath, objPath string) string {
	ws := s.workspace()
	if ws == nil {
		return ""
	}
	if pkg, ok := ws.snap.Packages[pkgPath]; ok && pkg.Root {
		if resolver, ok := s.resolverFor(ctx, needOpened); ok {
			doc, _ := resolver.SymbolDoc(ctx, pkgPath, objPath)
			return doc
		}
	}
	doc, err := ws.depProvider.DocAt(ctx, pkgPath, objPath)
	if err != nil {
		s.logger.Printf("server: dependency doc %s#%s: %v", pkgPath, objPath, err)
		return ""
	}
	return doc
}

// additionalTextEdits converts edits (in langfeat's byte-offset coordinate
// system, computed against text) into protocol.TextEdit values. An edit
// whose range cannot be converted (offset out of range for text) is
// dropped rather than failing the whole completion response — the same
// degrade-instead-of-fail policy toProtocolCodeAction uses for the
// identical conversion.
func additionalTextEdits(text []byte, edits []langfeat.Edit) []protocol.TextEdit {
	if len(edits) == 0 {
		return nil
	}
	out := make([]protocol.TextEdit, 0, len(edits))
	for _, e := range edits {
		rng, ok := offsetRangeToLSP(text, e.Range.StartOffset, e.Range.EndOffset)
		if !ok {
			continue
		}
		out = append(out, protocol.TextEdit{Range: rng, NewText: e.NewText})
	}
	return out
}

func (s *Server) handleSignatureHelp(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.SignatureHelpParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	var info *langfeat.SigInfo
	err := s.untilKnown(ctx, func() (unknown bool) {
		info, unknown = s.signature(ctx, &p)
		return unknown
	})
	if err != nil || info == nil {
		return nil, err
	}
	sigParams := make([]protocol.ParameterInformation, len(info.Params))
	for i, ps := range info.Params {
		sigParams[i] = protocol.ParameterInformation{Label: protocol.String(ps)}
	}
	var active protocol.Nullable[uint32]
	if info.ActiveParam >= 0 {
		active = protocol.NewNullable(uint32(min(info.ActiveParam, math.MaxUint32)))
	}
	// ActiveParameter is set both on the SignatureInformation (the
	// spec-preferred location since 3.16.0) and here, on SignatureHelp
	// itself: a client that has not adopted the newer per-signature field
	// reads only this top-level one, and — like gopls itself, which sets
	// both — would otherwise always see parameter 0 highlighted regardless
	// of where the cursor actually is.
	return &protocol.SignatureHelp{
		Signatures: []protocol.SignatureInformation{{
			Label:           info.Label,
			Documentation:   s.signatureDocumentation(info.Doc),
			Parameters:      sigParams,
			ActiveParameter: active,
		}},
		ActiveParameter: active,
	}, nil
}

// signature answers p from what is known now, nil for no call to help with;
// unknown reports that the answer lacks what only the index can tell.
func (s *Server) signature(ctx context.Context, p *protocol.SignatureHelpParams) (info *langfeat.SigInfo, unknown bool) {
	cf := s.checkedFileFrom(ctx, p.TextDocument.URI, p.Position, s.resolveFile)
	if !cf.ok {
		return nil, false
	}
	opts := []langfeat.HoverOption{langfeat.WithDeclarations(s.declarationFinder(ctx))}
	// Inside a string, help is for who asked for it or already sees it.
	if p.Context.TriggerKind == protocol.SignatureHelpTriggerKindInvoked || p.Context.IsRetrigger {
		opts = append(opts, langfeat.WithinString())
	}
	info, err := langfeat.SignatureHelp(cf.cp, cf.path, cf.offset, opts...)
	if err != nil {
		s.logger.Printf("server: signature help %s: %v", cf.path, err)
		return nil, false
	}
	if info == nil {
		return nil, cf.cp.Partial() && langfeat.CalleeUnknown(cf.cp, cf.path, cf.offset)
	}
	if cf.cp.Partial() && (langfeat.MentionsUnknownType(info.Label) || langfeat.MentionsUnknownType(info.Params...)) {
		return nil, true
	}
	return info, false
}

// signatureDocumentation writes doc, the callee's doc comment, the way the
// client asked for hovers.
func (s *Server) signatureDocumentation(doc string) *protocol.MarkupContent {
	style := s.hoverStyle()
	if style.plaintext {
		return &protocol.MarkupContent{Kind: protocol.MarkupKindPlainText, Value: doc}
	}
	return &protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: strings.TrimSuffix(commentMarkdown(doc, style), "\n")}
}

// completionDocumentation writes doc, a candidate's doc comment, the way the
// client asked for hovers: as a plain string unless it asked for markdown.
func (s *Server) completionDocumentation(doc string) protocol.InlayHintTooltip {
	style := s.hoverStyle()
	if !style.markdown {
		return protocol.String(doc)
	}
	return &protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: commentMarkdown(doc, style)}
}

// handleDocumentSymbol resolves ws through waitWorkspace, not workspace()
// directly, for the same reason checkedFile does (see its doc): a request
// arriving during golance's async initial graph load still gets a real
// answer, bounded by ctx, instead of an empty result for the window's whole
// duration.
func (s *Server) handleDocumentSymbol(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.DocumentSymbolParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return protocol.DocumentSymbolSlice(nil), nil //nolint:nilerr // a document that cannot be read has no symbols
	}
	from := answerSource{text: text}
	if kept, ok := s.answers.load(path, answerDocumentSymbols, &from); ok {
		return kept, nil
	}
	cp, ok := parsedSource(path, text)
	if !ok {
		return protocol.DocumentSymbolSlice(nil), nil
	}
	syms, err := langfeat.DocumentSymbols(cp, path)
	if err != nil {
		s.logger.Printf("server: document symbols %s: %v", path, err)
		return protocol.DocumentSymbolSlice(nil), nil
	}
	out := make(protocol.DocumentSymbolSlice, 0, len(syms))
	positions := overlay.NewUTF16PositionConverter(text)
	for i := range syms {
		if ds, ok := toDocumentSymbol(positions, &syms[i]); ok {
			out = append(out, ds)
		}
	}
	result := s.documentSymbolResult(p.TextDocument.URI, out)
	s.answers.store(path, answerDocumentSymbols, &keptAnswer{from: from, result: result, size: documentSymbolBytes * symbolCount(out)}, s.overlay.IsOpen)
	return result, nil
}

// documentSymbolResult is syms as the client takes them: as they are, or, as
// gopls answers a client that declares no support for the hierarchy, the
// top-level ones as a flat list.
func (s *Server) documentSymbolResult(doc uri.URI, syms protocol.DocumentSymbolSlice) protocol.DocumentSymbolResult {
	if !s.primary().flatSymbols.Load() {
		return syms
	}
	flat := make(protocol.SymbolInformationSlice, len(syms))
	for i := range syms {
		flat[i] = protocol.SymbolInformation{
			BaseSymbolInformation: protocol.BaseSymbolInformation{Name: syms[i].Name, Kind: syms[i].Kind},
			Location:              protocol.Location{URI: doc, Range: syms[i].Range},
		}
	}
	return flat
}

// documentSymbolBytes is about what one kept document symbol holds.
const documentSymbolBytes = 160

// symbolCount returns how many symbols syms holds, their children included.
func symbolCount(syms []protocol.DocumentSymbol) int {
	n := len(syms)
	for i := range syms {
		n += symbolCount(syms[i].Children)
	}
	return n
}

func toDocumentSymbol(positions *overlay.UTF16PositionConverter, sym *langfeat.Symbol) (protocol.DocumentSymbol, bool) {
	rng, ok := positions.Range(sym.Range.StartOffset, sym.Range.EndOffset)
	if !ok {
		return protocol.DocumentSymbol{}, false
	}
	selection, ok := positions.Range(sym.Selection.StartOffset, sym.Selection.EndOffset)
	if !ok {
		return protocol.DocumentSymbol{}, false
	}
	var detail *string
	if sym.Detail != "" {
		detail = &sym.Detail
	}
	children := make([]protocol.DocumentSymbol, 0, len(sym.Children))
	for i := range sym.Children {
		if cds, ok := toDocumentSymbol(positions, &sym.Children[i]); ok {
			children = append(children, cds)
		}
	}
	return protocol.DocumentSymbol{
		Name:           sym.Name,
		Detail:         detail,
		Kind:           documentSymbolKind(sym.Kind),
		Range:          rng,
		SelectionRange: selection,
		Children:       children,
	}, true
}

// setHintsEnabled records which inlay hint kinds are enabled for s, in
// s.hints. It is replaced wholesale (never mutated in place), so concurrent
// reads from hintsEnabled never race with a write.
func (s *Server) setHintsEnabled(enabled map[langfeat.HintKind]bool) {
	s.hints.Store(&enabled)
}

// hintsEnabled returns which inlay hint kinds are enabled for s. Every kind
// is enabled until setHintsEnabled has run (before "initialize" completes,
// and in tests that never call it), matching golance's default of every
// hint kind on unless a client's "hints" settings say otherwise.
func (s *Server) hintsEnabled() map[langfeat.HintKind]bool {
	if enabled := s.primary().hints.Load(); enabled != nil {
		return *enabled
	}
	return langfeat.ResolveHints(nil)
}

// handleInlayHint resolves ws through waitWorkspace, not workspace()
// directly, for the same reason checkedFile does (see its doc): a request
// arriving during golance's async initial graph load still gets a real
// answer, bounded by ctx, instead of an empty result for the window's whole
// duration — refreshOnWorkspaceReady's own workspace/inlayHint/refresh push
// still covers a client that gave up waiting on this one call.
func (s *Server) handleInlayHint(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.InlayHintParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	ws := s.waitWorkspace(ctx)
	if ws == nil {
		return []protocol.InlayHint{}, nil
	}
	cp, err := s.resolveFile(ctx, ws, path)
	if err != nil {
		s.logger.Printf("server: checked package for %s: %v", path, err)
		return []protocol.InlayHint{}, nil
	}
	text, ok := cp.FileText(path)
	if !ok {
		return []protocol.InlayHint{}, nil
	}
	start, end := clampedOffset(text, p.Range.Start), clampedOffset(text, p.Range.End)
	// Taken before the settings are read: a change in between only makes the
	// next request compute again.
	from := answerSource{check: weak.Make(cp), start: start, end: end, hints: s.primary().hints.Load()}
	if kept, ok := s.answers.load(path, answerInlayHints, &from); ok {
		return kept, nil
	}
	hints, err := langfeat.InlayHints(cp, path, start, end, s.hintsEnabled())
	if err != nil {
		s.logger.Printf("server: inlay hints %s: %v", path, err)
		return []protocol.InlayHint{}, nil
	}
	out := make([]protocol.InlayHint, 0, len(hints))
	// hints is sorted ascending by Offset (see langfeat.InlayHints), so a
	// single UTF16PositionConverter can convert every hint's offset in one
	// forward pass over text instead of the O(len(hints)*len(text)) a fresh
	// overlay.UTF16PositionForByteOffset call per hint would cost — the
	// difference between single-digit milliseconds and several hundred on a
	// large file with many hints.
	conv := overlay.NewUTF16PositionConverter(text)
	// The hints of one composite literal share their edits.
	edits := make(map[*langfeat.HintInsert][]protocol.TextEdit)
	held := 0
	for i := range hints {
		h := &hints[i]
		pos, ok := conv.Position(h.Offset)
		if !ok {
			continue
		}
		hint := inlayHintToLSP(pos, h)
		if len(h.Inserts) > 0 {
			first := &h.Inserts[0]
			if edits[first] == nil {
				edits[first] = hintEdits(conv, h.Inserts)
				held += textEditBytes * len(edits[first])
			}
			hint.TextEdits = edits[first]
		}
		out = append(out, hint)
	}
	held += inlayHintBytes * len(out)
	s.answers.store(path, answerInlayHints, &keptAnswer{from: from, result: out, size: held}, s.overlay.IsOpen)
	return out, nil
}

// inlayHintBytes and textEditBytes are about what one kept inlay hint and one
// of its edits hold.
const (
	inlayHintBytes = 160
	textEditBytes  = 48
)

// clampedOffset is byteOffsetForPosition for a range, which may end past its
// line or the document: that means the end of either.
func clampedOffset(text []byte, pos protocol.Position) int {
	if offset, ok := byteOffsetForPosition(text, pos); ok {
		return offset
	}
	offset := 0
	for range pos.Line {
		n := bytes.IndexByte(text[offset:], '\n')
		if n < 0 {
			return len(text)
		}
		offset += n + 1
	}
	if n := bytes.IndexByte(text[offset:], '\n'); n >= 0 {
		return offset + n
	}
	return len(text)
}

// hintEdits converts the insertions of a hint into text edits.
func hintEdits(conv *overlay.UTF16PositionConverter, inserts []langfeat.HintInsert) []protocol.TextEdit {
	out := make([]protocol.TextEdit, 0, len(inserts))
	for _, in := range inserts {
		if pos, ok := conv.Position(in.Offset); ok {
			out = append(out, protocol.TextEdit{Range: protocol.Range{Start: pos, End: pos}, NewText: in.Text})
		}
	}
	return out
}

// inlayHintToLSP builds the protocol.InlayHint for h at pos: its render
// kind maps to protocol.InlayHintKind, and padding is set only where h
// requests it (an unset *bool omits the field, which a client treats the
// same as an explicit false).
func inlayHintToLSP(pos protocol.Position, h *langfeat.Hint) protocol.InlayHint {
	hint := protocol.InlayHint{Position: pos, Label: protocol.String(h.Label)}
	switch h.Render {
	case langfeat.RenderType:
		hint.Kind = protocol.InlayHintKindType
	case langfeat.RenderParameter:
		hint.Kind = protocol.InlayHintKindParameter
	}
	if h.PaddingLeft {
		hint.PaddingLeft = boolPtr(true)
	}
	if h.PaddingRight {
		hint.PaddingRight = boolPtr(true)
	}
	return hint
}

func boolPtr(b bool) *bool { return &b }

// handleFormatting answers textDocument/formatting with gofmt's layout and, as
// gopls, no change of imports.
func (s *Server) handleFormatting(_ context.Context, params json.RawMessage) (any, error) {
	var p protocol.DocumentFormattingParams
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
		// rather than failing the request. Logged (not just discarded) so
		// an unexpectedly persistent failure is still visible in server
		// logs rather than silently indistinguishable from "nothing to
		// format."
		s.logger.Printf("server: format %s: %v", path, err)
		return []protocol.TextEdit{}, nil
	}
	if bytes.Equal(text, formatted) {
		return []protocol.TextEdit{}, nil
	}
	edits, ok := formattingTextEdits(text, formatted)
	if !ok {
		return []protocol.TextEdit{}, nil
	}
	return edits, nil
}

// formattingTextEdits converts text -> formatted into the minimal set of
// LSP TextEdits confined to the changed lines (internal/diff.Lines),
// instead of one edit replacing the whole file -- matching gopls's own
// textDocument/formatting, which diffs the formatted output against the
// source rather than replacing it outright (gopls@v0.23.0's
// internal/golang/format.go, computeTextEdits). ok is false if any edit's
// byte offset cannot be converted to a UTF-16 position, degraded to "no
// edits" like every other formatting failure in handleFormatting, rather
// than a wire error.
func formattingTextEdits(text, formatted []byte) ([]protocol.TextEdit, bool) {
	edits := diff.Lines(text, formatted)
	out := make([]protocol.TextEdit, 0, len(edits))
	for _, e := range edits {
		start, ok1 := overlay.UTF16PositionForByteOffset(text, e.Start)
		end, ok2 := overlay.UTF16PositionForByteOffset(text, e.End)
		if !ok1 || !ok2 {
			return nil, false
		}
		out = append(out, protocol.TextEdit{Range: protocol.Range{Start: start, End: end}, NewText: e.New})
	}
	return out, true
}

// countWholeRetry tells the debug log that the file check completion was
// answered from did not do for path.
func (s *Server) countWholeRetry(path string) {
	if ws := s.workspace(); ws != nil {
		ws.engine.CountAnswer("ranked", path, check.NeedsWholePackage)
	}
}
