package server

import (
	"context"
	"slices"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/langfeat"
)

// sourceActions returns the actions of the "source" kinds only allows that act
// on a whole document.
func (s *Server) sourceActions(ctx context.Context, p *protocol.CodeActionParams, only []protocol.CodeActionKind) []protocol.CodeAction {
	if !kindRequested(only, protocol.CodeActionKindSourceFixAll) {
		return nil
	}
	ws := s.workspace()
	// Saving asks for the kind by name, which is worth waiting for.
	named := len(p.Context.Only) > 0
	if ws == nil && (named || p.Context.TriggerKind != protocol.CodeActionTriggerKindAutomatic) {
		ws = s.waitWorkspace(ctx)
	}
	site, ok := s.actionSite(ctx, ws, p.TextDocument.URI.FsPath())
	if !ok {
		return nil
	}
	action, ok := s.fixAllAction(ctx, &site)
	if !ok {
		return nil
	}
	return []protocol.CodeAction{action}
}

// fixAllAction returns the source.fixAll action of site's document: one edit
// making every fix the enabled analyzers can make without asking.
func (s *Server) fixAllAction(ctx context.Context, site *actionSite) (protocol.CodeAction, bool) {
	none := protocol.CodeAction{}
	enabled := analysis.FixAllAnalyzers(s.analyzers.enabled())
	if len(enabled) == 0 {
		return none, false
	}
	driver, err := s.analyzers.driverFor(site.ws)
	if err != nil {
		s.logger.Printf("server: fix all: %v", err)
		return none, false
	}
	// The published findings lag behind typing; these describe the content
	// just checked.
	findings, err := driver.Analyze(ctx, s.analyzers.packageOf(site.cp), enabled)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("server: fix all in %s: %v", site.path, err)
		}
		return none, false
	}
	fixes := analysis.SafeFixes(findings, site.path)
	if len(fixes) == 0 {
		return none, false
	}
	change := langfeat.FileChange{File: site.path, Before: slices.Clone(site.text)}
	for _, e := range fixes {
		change.Edits = append(change.Edits, langfeat.Edit{
			Range:   langfeat.Range{StartOffset: e.Start, EndOffset: e.End},
			NewText: e.NewText,
		})
	}
	edit, err := s.workspaceEdit([]langfeat.FileChange{change})
	if err != nil {
		s.logger.Printf("server: fix all in %s: %v", site.path, err)
		return none, false
	}
	kind := protocol.CodeActionKindSourceFixAll
	return protocol.CodeAction{Title: "Fix all", Kind: &kind, Edit: edit}, true
}
