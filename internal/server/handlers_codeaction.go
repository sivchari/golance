package server

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strings"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/xref"
)

// registerCodeActionHandlers registers textDocument/codeAction and
// codeAction/resolve on s.rpc.
func (s *Server) registerCodeActionHandlers() {
	s.rpc.Handle(protocol.MethodTextDocumentCodeAction, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentCodeAction, (*Server).handleCodeAction))
	s.rpc.Handle(protocol.MethodCodeActionResolve, rpc.Interactive, s.routed((*Server).handleCodeActionResolve))
}

// codeActionKinds lists every kind of action textDocument/codeAction offers.
func codeActionKinds() []protocol.CodeActionKind {
	kinds := []protocol.CodeActionKind{protocol.CodeActionKindQuickFix, protocol.CodeActionKindSourceOrganizeImports, protocol.CodeActionKindSourceFixAll, kindSourceDoc, kindSourceAssembly}
	for _, k := range langfeat.RefactorKinds {
		if kind := protocol.CodeActionKind(k); kind != protocol.CodeActionKindQuickFix {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// handleCodeAction answers textDocument/codeAction: the
// source.organizeImports action (offered whenever it would change the
// file), quickfixes for the diagnostics in params.Context.Diagnostics and
// the refactorings at params.Range. All are filtered against
// params.Context.Only; a request the editor made on its own that names no
// kind gets quickfixes only, so that moving the cursor stays cheap and
// quiet.
func (s *Server) handleCodeAction(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.CodeActionParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil, err
	}

	only := p.Context.Only
	if len(only) == 0 && p.Context.TriggerKind == protocol.CodeActionTriggerKindAutomatic {
		only = []protocol.CodeActionKind{protocol.CodeActionKindQuickFix}
	}

	var out []protocol.CodeAction
	sites := &siteLookup{s: s, path: path}
	// A request naming no kind lists whatever applies, so organizing is
	// only worth computing when the imports could change; one asking for it,
	// as on save, gets it computed regardless.
	if kindRequested(only, protocol.CodeActionKindSourceOrganizeImports) && (len(only) > 0 || s.importsNeedOrganizing(ctx, sites)) {
		a, ok, err := langfeat.OrganizeImportsActionChoosing(path, text, s.importChooser(ctx, path))
		if err != nil {
			s.logger.Printf("server: organize imports code action for %s: %v", path, err)
		} else if ok {
			out = append(out, s.toProtocolCodeAction(path, text, nil, a))
		}
	}
	refactored := s.refactorActions(ctx, &p, only, sites)
	if kindRequested(only, protocol.CodeActionKindQuickFix) {
		if err := s.awaitImportCandidates(ctx, p.Context.Diagnostics); err != nil {
			return nil, err
		}
		out = append(out, unrepeated(s.quickFixActions(path, text, p.Context.Diagnostics), refactored)...)
		out = append(out, unrepeated(s.analyzers.actions(path, text, p.Context.Diagnostics), refactored)...)
		out = append(out, s.fixActions(path, text, p.Range, s.importDiagnostics(path, text))...)
		out = append(out, s.goGetActions(path, p.Context.Diagnostics)...)
	}
	out = append(out, s.sourceActions(ctx, &p, only, sites)...)
	return append(out, refactored...), nil
}

// unrepeated returns the fixes that no action in others already offers under
// the same title for the same diagnostic. The other action is the one kept: it
// knows the types, so it can remove what a fix made from the syntax can only
// blank, and it is offered before the analyzers have run.
func unrepeated(fixes, others []protocol.CodeAction) []protocol.CodeAction {
	return slices.DeleteFunc(fixes, func(fix protocol.CodeAction) bool {
		return slices.ContainsFunc(others, func(other protocol.CodeAction) bool {
			return other.Title == fix.Title && reflect.DeepEqual(other.Diagnostics, fix.Diagnostics)
		})
	})
}

// kindRequested reports whether kind satisfies only: either only is empty
// (the client accepts any kind) or kind equals, or is a dotted refinement
// of, one of only's entries — e.g. only=["source"] accepts
// "source.organizeImports".
func kindRequested(only []protocol.CodeActionKind, kind protocol.CodeActionKind) bool {
	if len(only) == 0 {
		return true
	}
	for _, o := range only {
		if o == kind || strings.HasPrefix(string(kind), string(o)+".") {
			return true
		}
	}
	return false
}

// quickFixActions returns one protocol.CodeAction per fixable diagnostic
// in diags.
//
// Known limitation: diags' Range positions are resolved against text, read
// fresh from the overlay/disk at request time, not against whatever content
// was current when the client's diagnostic was originally published. If the
// user edits the file between publishDiagnostics and this codeAction
// request with a same-length change, byteOffsetForPosition can silently
// resolve to the wrong symbol. This is a narrow window bounded by an
// LSP-protocol structural limit — protocol.Diagnostic carries no document
// version — so a proper fix needs a Diagnostic.Data round-trip; out of
// scope here.
func (s *Server) quickFixActions(path string, text []byte, diags []protocol.Diagnostic) []protocol.CodeAction {
	var out []protocol.CodeAction
	for i := range diags {
		d := &diags[i]
		offset, ok := byteOffsetForPosition(text, d.Range.Start)
		if !ok {
			continue
		}
		msg, ok := diagnosticMessage(d)
		if !ok {
			continue
		}
		for _, a := range s.quickFixesForMessage(path, text, offset, msg) {
			out = append(out, s.toProtocolCodeAction(path, text, d, a))
		}
	}
	return out
}

// diagnosticMessage extracts d.Message's plain text, or ok=false if it is
// not the protocol.String variant every golance diagnostic is published as
// (see publishDiagnostics) — a well-behaved client echoes back exactly
// what it received, so this is never false in practice.
func diagnosticMessage(d *protocol.Diagnostic) (string, bool) {
	s, ok := d.Message.(protocol.String)
	return string(s), ok
}

// quickFixesForMessage dispatches one diagnostic message to the langfeat
// fix that handles it, recognized by the fixed substrings the Go compiler
// uses for these diagnostics (see internal/check.Diagnostics, which
// reports go/types errors verbatim).
func (s *Server) quickFixesForMessage(path string, text []byte, offset int, msg string) []langfeat.CodeAction {
	switch {
	case strings.Contains(msg, "imported and not used"):
		if a, ok, err := langfeat.UnusedImportFix(path, text, offset); err == nil && ok {
			return []langfeat.CodeAction{a}
		}
	case strings.Contains(msg, "declared and not used"):
		if a, ok, err := langfeat.UnusedVarFix(path, text, offset); err == nil && ok {
			return []langfeat.CodeAction{a}
		}
	default:
		if name, ok := strings.CutPrefix(msg, "undefined: "); ok {
			return s.addImportFixes(path, text, offset, name)
		}
	}
	return nil
}

// addImportFixes returns one AddImportFix CodeAction per package the
// workspace index knows an exported symbol named name in, or nil if the
// index is not ready yet or knows of none.
func (s *Server) addImportFixes(path string, text []byte, offset int, name string) []langfeat.CodeAction {
	idx := s.idx.Load()
	ws := s.workspace()
	if idx == nil || ws == nil {
		return nil
	}
	// s.pkgPathForFile, not ws.fileToPkg directly: an in-package _test.go
	// file (which ws.fileToPkg never lists — see internal/graph's loadMode)
	// still needs its own "undefined: X" quick fix resolved against its
	// containing package, via pkgPathForFile's directory fallback.
	pkgPath, ok := s.pkgPathForFile(path)
	if !ok {
		return nil
	}
	candidates, err := importCandidates(idx.resolver, ws, pkgPath, name)
	if err != nil {
		s.logger.Printf("server: import candidates for %q in %s: %v", name, path, err)
		return nil
	}
	if len(candidates) == 0 {
		return nil
	}
	actions, err := langfeat.AddImportFix(path, text, offset, name, candidates)
	if err != nil {
		s.logger.Printf("server: add-import code action for %s: %v", path, err)
		return nil
	}
	return actions
}

// importCandidates returns one langfeat.ImportCandidate per package other
// than pkgPath that exports a package-level symbol named exactly name,
// resolved via resolver's name index.
func importCandidates(resolver *xref.Resolver, ws *workspace, pkgPath, name string) ([]langfeat.ImportCandidate, error) {
	// Not the request's ctx: this is a single bounded-size name index scan,
	// not one of the cancellation-sensitive query paths.
	matches, err := resolver.WorkspaceSymbol(context.Background(), name)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []langfeat.ImportCandidate
	for _, m := range matches {
		if m.Name != name || m.Container == pkgPath || seen[m.Container] || !isImportableKind(m.Kind) {
			continue
		}
		pkgName, ok := packageNameOf(ws, m.Container)
		if !ok {
			continue
		}
		seen[m.Container] = true
		out = append(out, langfeat.ImportCandidate{PackageName: pkgName, ImportPath: m.Container})
	}
	return out, nil
}

// isImportableKind reports whether kind is a package-level declaration an
// import can bring into scope — excluding index.KindMethod and
// index.KindField, which are only reachable through a receiver or
// selector and can never be the target of "undefined: Name".
func isImportableKind(kind uint8) bool {
	switch kind {
	case index.KindFunc, index.KindType, index.KindInterface, index.KindVar, index.KindConst:
		return true
	default:
		return false
	}
}

// packageNameOf returns pkgPath's actual declared package name (read from
// its package clause), since that can differ from its import path's last
// component.
func packageNameOf(ws *workspace, pkgPath string) (string, bool) {
	pkg, ok := ws.snap.Packages[pkgPath]
	if !ok || len(pkg.GoFiles) == 0 {
		return "", false
	}
	astFile, err := parser.ParseFile(token.NewFileSet(), pkg.GoFiles[0], nil, parser.PackageClauseOnly)
	if err != nil {
		return "", false
	}
	return astFile.Name.Name, true
}

// toProtocolCodeAction converts a langfeat.CodeAction into a
// protocol.CodeAction for path's document, attaching diag (if non-nil) as
// the diagnostic it resolves.
func (s *Server) toProtocolCodeAction(path string, text []byte, diag *protocol.Diagnostic, a langfeat.CodeAction) protocol.CodeAction {
	edits := make([]protocol.TextEdit, 0, len(a.Edits))
	for _, e := range a.Edits {
		rng, ok := offsetRangeToLSP(text, e.Range.StartOffset, e.Range.EndOffset)
		if !ok {
			continue
		}
		edits = append(edits, protocol.TextEdit{Range: rng, NewText: e.NewText})
	}
	kind := actionKindToProtocol(a.Kind)
	out := protocol.CodeAction{
		Title: a.Title,
		Kind:  &kind,
		Edit:  &protocol.WorkspaceEdit{Changes: map[uri.URI][]protocol.TextEdit{uri.File(path): edits}},
	}
	if diag != nil {
		out.Diagnostics = []protocol.Diagnostic{*diag}
	}
	return out
}

func actionKindToProtocol(k langfeat.ActionKind) protocol.CodeActionKind {
	if k == langfeat.ActionSourceOrganizeImports {
		return protocol.CodeActionKindSourceOrganizeImports
	}
	return protocol.CodeActionKindQuickFix
}
