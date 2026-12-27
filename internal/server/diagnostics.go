package server

import (
	"context"
	"maps"
	"slices"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
)

// refreshInlayHintsTimeout bounds how long refreshInlayHints waits for the
// client's workspace/inlayHint/refresh response, so a client that never
// answers cannot leak the goroutine publishDiagnostics starts for it.
const refreshInlayHintsTimeout = 5 * time.Second

// refreshSemanticTokensTimeout bounds how long refreshSemanticTokens waits
// for the client's workspace/semanticTokens/refresh response, matching
// refreshInlayHintsTimeout's reasoning.
const refreshSemanticTokensTimeout = 5 * time.Second

// refreshCodeLensTimeout bounds how long refreshCodeLens waits for the
// client's workspace/codeLens/refresh response, matching
// refreshInlayHintsTimeout's reasoning.
const refreshCodeLensTimeout = 5 * time.Second

// errorCodeURL precedes a type error's code to give the address of its
// documentation, the one gopls links to.
const errorCodeURL = "https://pkg.go.dev/golang.org/x/tools/internal/typesinternal#"

// publishDiagnostics is registered as check.Options.OnResult: it converts a
// recheck's diagnostics into textDocument/publishDiagnostics notifications,
// one per file. Every open file res is authoritative for — res.Files, the
// files that unit was actually checked against, not just res.Dir's open
// files (a directory can hold two independent units, its base package and
// its external "_test" package, each publishing its own Result for the
// same Dir over a disjoint file set — see internal/check's unitKey) — gets
// a notification: files with diagnostics get them, and every other such
// file gets an empty list — whether it previously had diagnostics that are
// now gone, or it has never had any diagnostics at all — so the client can
// tell a file is clean instead of hearing nothing. A file that is not open,
// or that this unit is not authoritative for, is sent an empty list only when
// the client was shown errors the index had recorded for it:
// the latter matters now that two units can share res.Dir, so one
// publishing must not clear or otherwise speak for a file only the other
// one checked. A partial result is published by publishPartial instead.
func (s *Server) publishDiagnostics(res *check.Result) {
	switch {
	case res.Subset:
		// The unit's own result follows, and asks for the refreshes.
		s.publishSubset(res)
		return
	// A package nothing is open in is the index's to speak for, once it can:
	// what were sent from here the index would never withdraw.
	case s.indexDiags.verified.Load() && !s.hasOpenGoFile(res.Dir):
	case res.Partial:
		s.publishPartial(res)
	default:
		s.publishComplete(res)
	}
	s.pushPullBasedRefreshes()
}

// publishSubset publishes the diagnostics of the files a result was computed
// for ahead of their unit, leaving those of its other files as they are.
func (s *Server) publishSubset(res *check.Result) {
	byFile := groupDiagsByFile(res.Diags)

	// An analysis of what was checked before must not publish over these.
	s.analyzers.publishMu.Lock()
	defer s.analyzers.publishMu.Unlock()
	s.analyzers.superseded(res.PkgPath)

	// Held until they are sent, as for a unit's own result, so that no reading
	// of the index comes between.
	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()
	// A file closed since it was checked is the index's again, which would not
	// take back what was sent for it here.
	files := slices.DeleteFunc(slices.Clone(res.Files), func(file string) bool {
		_, _, _, open := s.overlay.Get(uri.File(file))
		return !open
	})
	found := make(map[string]bool, len(byFile))
	for f := range byFile {
		found[f] = true
	}
	// Those it shows clean are among files, which are all sent.
	s.claimCheckedLocked(res.Dir, files, found)
	s.updateSubsetFiles(res.PkgPath, files, byFile)

	for _, file := range files {
		s.notifyDiagnostics(file, byFile[file])
	}
}

// updateSubsetFiles records in s.diagFiles[pkgPath] which of files now have
// diagnostics, those in byFile.
func (s *Server) updateSubsetFiles(pkgPath string, files []string, byFile map[string][]protocol.Diagnostic) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	published := s.diagFiles[pkgPath]
	if published == nil {
		published = make(map[string]bool)
		s.diagFiles[pkgPath] = published
	}
	for _, file := range files {
		delete(s.syntaxOnly, file)
		if byFile[file] == nil {
			delete(published, file)
		} else {
			published[file] = true
		}
	}
}

func (s *Server) publishComplete(res *check.Result) {
	byFile := groupDiagsByFile(res.Diags)

	// Type errors go out at once, together with whatever analyzers already
	// found for this exact content.
	s.analyzers.publishMu.Lock()
	defer s.analyzers.publishMu.Unlock()
	// Analyzers would read the types a pending import leaves invalid. While
	// the index is being built they would check the dependencies from source
	// beside the closure, several hundred megabytes on a large module, for
	// findings that are computed again once it is there.
	if res.Pending || s.answeringCold() {
		s.analyzers.superseded(res.PkgPath)
	} else {
		for file, found := range s.analyzers.checked(res, byFile) {
			byFile[file] = mergeFindings(byFile[file], found)
		}
	}

	owned := make(map[string]bool, len(res.Files))
	for _, f := range res.Files {
		owned[f] = true
	}
	s.addClosedClauseDiagnostics(res, byFile)

	s.indexDiags.mu.Lock()
	defer s.indexDiags.mu.Unlock()

	found := make(map[string]bool, len(byFile))
	for f := range byFile {
		found[f] = true
	}
	clean := s.claimCheckedLocked(res.Dir, res.Files, found)
	empty := s.updateDiagFiles(res.PkgPath, res.Dir, owned, byFile)
	for _, f := range clean {
		if !slices.Contains(empty, f) {
			empty = append(empty, f)
		}
	}

	for _, file := range empty {
		s.notifyDiagnostics(file, nil)
	}
	for file, diags := range byFile {
		s.notifyDiagnostics(file, diags)
	}
}

// publishPartial publishes only the syntax errors of a check that was missing
// dependencies: any type error may follow from that, in the importing file or
// in another one of the package. A file without one is not spoken of, so what
// was last published for it stays, unless those were syntax errors.
//
// The check that replaces it follows the opening of the index. A partial
// result arriving after that, from a check overtaken by it, asks for one.
func (s *Server) publishPartial(res *check.Result) {
	var syntax []check.Diag
	for _, d := range res.Diags {
		if d.Source == check.SourceSyntax {
			syntax = append(syntax, d)
		}
	}
	byFile := groupDiagsByFile(syntax)

	// An analysis of what was checked before must not publish over these.
	s.analyzers.publishMu.Lock()
	defer s.analyzers.publishMu.Unlock()
	s.analyzers.superseded(res.PkgPath)

	s.indexDiags.mu.Lock()
	fixed := s.updateSyntaxFiles(res.PkgPath, res.Files, byFile)
	s.markPublishedElsewhereLocked(fixed)
	s.markPublishedElsewhereLocked(slices.Collect(maps.Keys(byFile)))

	for _, file := range fixed {
		s.notifyDiagnostics(file, nil)
	}
	for file, diags := range byFile {
		s.notifyDiagnostics(file, diags)
	}
	s.indexDiags.mu.Unlock()

	if s.gateLifted() {
		// Not from here: OnResult must not call into the engine.
		s.spawn(func(context.Context) {
			if ws := s.workspace(); ws != nil {
				ws.engine.InvalidateDependency([]string{res.Dir})
			}
		})
	}
}

// gateLifted reports whether checks get all the dependencies there are: the
// index is open, or none is coming.
func (s *Server) gateLifted() bool {
	return s.idx.Load() != nil || s.status.state() == indexNone
}

// pushPullBasedRefreshes tells a client that declared refreshSupport for a
// pull-based feature (inlay hints, code lens) that its currently shown
// answer may now be stale — e.g. res reflects an edit to a dependency, not
// the open file's own didChange, so the client's usual re-request-on-edit
// behavior never fires for it. Each push runs via s.rpc.Go (detached, not
// awaited here): publishDiagnostics, this method's only caller, must not
// block for long, and Request itself blocks until the client responds.
func (s *Server) pushPullBasedRefreshes() {
	if s.primary().inlayHintRefreshSupport.Load() {
		s.spawn(s.refreshInlayHints)
	}
	// A code lens computed off a since-fixed cold-gate import (e.g. a
	// _test.go file's matchTestFunc signature check, see
	// TestOpenIndexAfterBuild_PushesCodeLensAndInlayHintRefreshOnSelfHeal)
	// needs the same unprompted nudge: codeLens is pull-based too, and a
	// client is not expected to re-request it on its own just because an
	// unrelated recheck happened.
	if s.primary().codeLensRefreshSupport.Load() {
		s.spawn(s.refreshCodeLens)
	}
}

// groupDiagsByFile buckets diags by file into protocol.Diagnostic values.
func groupDiagsByFile(diags []check.Diag) map[string][]protocol.Diagnostic {
	byFile := make(map[string][]protocol.Diagnostic)
	for _, d := range diags {
		byFile[d.File] = append(byFile[d.File], protocolDiagnostic(&d))
	}
	return byFile
}

// protocolDiagnostic converts a parse or type error to its LSP form.
func protocolDiagnostic(d *check.Diag) protocol.Diagnostic {
	out := protocol.Diagnostic{
		Range: protocol.Range{
			Start: protocol.Position{Line: d.StartLine, Character: d.StartCol},
			End:   protocol.Position{Line: d.EndLine, Character: d.EndCol},
		},
		Severity: diagnosticSeverity(d.Severity),
		Source:   protocol.NewOptional(d.Source),
		Message:  protocol.String(d.Message),
	}
	if d.Code != "" {
		out.Code = protocol.String(d.Code)
		out.CodeDescription = protocol.CodeDescription{Href: uri.URI(errorCodeURL + d.Code)}
	}
	if d.Unnecessary {
		out.Tags = protocol.NewDiagnosticTags(protocol.DiagnosticTagUnnecessary)
	}
	for _, r := range d.Related {
		out.RelatedInformation = append(out.RelatedInformation, protocol.DiagnosticRelatedInformation{
			Location: protocol.Location{
				URI: uri.File(r.File),
				Range: protocol.Range{
					Start: protocol.Position{Line: r.StartLine, Character: r.StartCol},
					End:   protocol.Position{Line: r.EndLine, Character: r.EndCol},
				},
			},
			Message: r.Message,
		})
	}
	return out
}

// updateDiagFiles reconciles s.diagFiles[pkgPath] (the set of files pkgPath
// last published diagnostics for) against byFile, and returns every owned
// file that must now be published an empty diagnostics list: one that had
// diagnostics before but has none now, or that is open and owned but has
// never been published anything.
func (s *Server) updateDiagFiles(pkgPath, dir string, owned map[string]bool, byFile map[string][]protocol.Diagnostic) []string {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	prev := s.diagFiles[pkgPath]
	next := make(map[string]bool, len(byFile))
	for file := range byFile {
		next[file] = true
		delete(s.syntaxOnly, file)
	}

	var empty []string
	for file := range prev {
		if !next[file] {
			empty = append(empty, file)
			delete(s.syntaxOnly, file)
		}
	}
	for _, file := range s.overlay.OpenFilesInDir(dir) {
		if !owned[file] || next[file] || prev[file] {
			continue
		}
		empty = append(empty, file)
	}

	s.diagFiles[pkgPath] = next
	return empty
}

// updateSyntaxFiles is updateDiagFiles for a partial result, whose byFile
// holds syntax errors only. It returns those of files whose syntax errors,
// published by an earlier partial result, are gone.
func (s *Server) updateSyntaxFiles(pkgPath string, files []string, byFile map[string][]protocol.Diagnostic) []string {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	published := s.diagFiles[pkgPath]
	if published == nil {
		published = make(map[string]bool)
		s.diagFiles[pkgPath] = published
	}
	if s.syntaxOnly == nil {
		s.syntaxOnly = make(map[string]bool)
	}
	var fixed []string
	for _, file := range files {
		if byFile[file] == nil && s.syntaxOnly[file] {
			delete(published, file)
			delete(s.syntaxOnly, file)
			fixed = append(fixed, file)
		}
	}
	for file := range byFile {
		published[file] = true
		s.syntaxOnly[file] = true
	}
	return fixed
}

// refreshInlayHints sends workspace/inlayHint/refresh, asking the client to
// re-request inlay hints for every currently shown document. Per the LSP
// spec this refresh is global (the request carries no params), so it is
// sent regardless of which directory's recheck triggered it.
func (s *Server) refreshInlayHints(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, refreshInlayHintsTimeout)
	defer cancel()
	if _, err := s.rpc.Request(ctx, protocol.MethodWorkspaceInlayHintRefresh, nil); err != nil {
		s.logger.Printf("server: refresh inlay hints: %v", err)
	}
}

// refreshSemanticTokens sends workspace/semanticTokens/refresh, asking the
// client to re-request semantic tokens for every currently shown document.
// Per the LSP spec this refresh is global (the request carries no params),
// matching refreshInlayHints.
func (s *Server) refreshSemanticTokens(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, refreshSemanticTokensTimeout)
	defer cancel()
	if _, err := s.rpc.Request(ctx, protocol.MethodWorkspaceSemanticTokensRefresh, nil); err != nil {
		s.logger.Printf("server: refresh semantic tokens: %v", err)
	}
}

// refreshCodeLens sends workspace/codeLens/refresh, asking the client to
// re-request code lenses for every currently shown document. Per the LSP
// spec this refresh is global (the request carries no params), matching
// refreshInlayHints.
func (s *Server) refreshCodeLens(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, refreshCodeLensTimeout)
	defer cancel()
	if _, err := s.rpc.Request(ctx, protocol.MethodWorkspaceCodeLensRefresh, nil); err != nil {
		s.logger.Printf("server: refresh code lens: %v", err)
	}
}

// sendDiagnostics publishes diags as the whole list of file.
func (s *Server) sendDiagnostics(file string, diags []protocol.Diagnostic) {
	params := &protocol.PublishDiagnosticsParams{
		URI:         uri.File(file),
		Diagnostics: diags,
	}
	// Set Version whenever the file is still open, so the client can
	// discard/reconcile this publish against whatever version it currently
	// has instead of trusting an out-of-order notification blindly. A file
	// this reports on is always open (see publishDiagnostics's doc), so
	// !ok here only means it was closed in the narrow window between that
	// check and this notification.
	if _, version, _, ok := s.overlay.Get(uri.File(file)); ok {
		params.Version = protocol.NewOptional(version)
	}
	err := s.rpc.Notify(protocol.MethodTextDocumentPublishDiagnostics, params)
	if err != nil {
		s.logger.Printf("server: publish diagnostics for %s: %v", file, err)
	}
}

func diagnosticSeverity(sev check.Severity) protocol.DiagnosticSeverity {
	if sev == check.SeverityWarning {
		return protocol.DiagnosticSeverityWarning
	}
	return protocol.DiagnosticSeverityError
}
