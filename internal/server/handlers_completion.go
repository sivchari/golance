package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/langfeat"
)

// completionClient is what the client declared about completion at
// initialize.
type completionClient struct {
	snippets      bool
	insertReplace bool
	deprecatedTag bool
	deprecated    bool
	preselect     bool
}

// setEditorPreferences replaces the feature settings that requests read as
// they come; an unset one restores its default. Whatever reads configuration,
// at any time, applies it here.
func (s *Server) setEditorPreferences(f featureSettings) { s.editorPrefs.Store(&f) }

// editorPreferences returns the feature settings of the connection.
func (s *Server) editorPreferences() featureSettings {
	if f := s.primary().editorPrefs.Load(); f != nil {
		return *f
	}
	return featureSettings{}
}

// localPrefix returns the local setting.
func (s *Server) localPrefix() string {
	if local := s.editorPreferences().local; local != nil {
		return *local
	}
	return ""
}

// setCompletionClient records from an initialize request how completion
// items must be shaped for this client.
func (s *Server) setCompletionClient(p *protocol.InitializeParams) {
	var client completionClient
	if td := p.Capabilities.TextDocument; td != nil && td.Completion != nil && td.Completion.CompletionItem != nil {
		item := td.Completion.CompletionItem
		client.snippets = isTrue(item.SnippetSupport)
		client.insertReplace = isTrue(item.InsertReplaceSupport)
		client.deprecated = isTrue(item.DeprecatedSupport)
		client.preselect = isTrue(item.PreselectSupport)
		client.deprecatedTag = slices.Contains(item.TagSupport.ValueSet, protocol.CompletionItemTagDeprecated)
	}
	s.completionClient.Store(&client)
}

func isTrue(b *bool) bool { return b != nil && *b }

// completionClientOf returns the recorded client capabilities. A server that
// has not been initialized serves the plainest client there is.
func (s *Server) completionClientOf() completionClient {
	// The primary session holds what the client said of itself.
	if c := s.primary().completionClient.Load(); c != nil {
		return *c
	}
	return completionClient{}
}

// completionSnippetOptions returns the options the client's capabilities
// and the user's settings determine. Placeholders are off, postfix snippets
// and function calls on by default, as in gopls.
func (s *Server) completionSnippetOptions() langfeat.CompletionOptions {
	prefs := s.editorPreferences()
	return langfeat.CompletionOptions{
		Snippets:     s.completionClientOf().snippets,
		Placeholders: isTrue(prefs.usePlaceholders),
		Postfix:      prefs.postfix == nil || *prefs.postfix,
		BareCalls:    prefs.completeFunctionCalls != nil && !*prefs.completeFunctionCalls,
		Local:        s.localPrefix(),
	}
}

// handleCompletion answers textDocument/completion with a bare item array,
// or with a list marked incomplete when candidates were left out, so that
// the client asks again instead of filtering what it has.
func (s *Server) handleCompletion(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.CompletionParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	var (
		cf     checkedFileResult
		list   *langfeat.CompletionList
		failed error
	)
	if err := s.untilKnown(ctx, func() (unknown bool) {
		cf, list, failed = s.completionCandidates(ctx, &p)
		return list != nil && cf.cp.Partial() && lacksTypes(cf, list.Items)
	}); err != nil {
		return nil, err
	}
	if list == nil {
		if failed != nil {
			return nil, failed
		}
		return protocol.CompletionItemSlice(nil), nil
	}
	if list.Unimported {
		s.appendUnimported(ctx, cf, list)
	}
	out := s.toProtocolCompletion(cf.text, list, list.Items)
	if list.IsIncomplete {
		return &protocol.CompletionList{IsIncomplete: true, Items: out}, nil
	}
	return protocol.CompletionItemSlice(out), nil
}

// packageClauseItems returns the package clauses offered at p, nil unless p is
// where the clause a Go file lacks can be written.
func (s *Server) packageClauseItems(p *protocol.CompletionParams) []protocol.CompletionItem {
	path := p.TextDocument.URI.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil
	}
	offset, ok := byteOffsetForPosition(text, p.Position)
	if !ok {
		return nil
	}
	list := langfeat.PackageClauseCompletion(path, text, offset, s.overlay.ReadFile)
	if list == nil {
		return nil
	}
	return s.toProtocolCompletion(text, list, list.Items)
}

// completionCandidates returns what the checked package of p's file offers at
// p, nil where there is nothing to complete against. It fails only when ctx
// ends.
func (s *Server) completionCandidates(ctx context.Context, p *protocol.CompletionParams) (checkedFileResult, *langfeat.CompletionList, error) {
	cf := s.checkedFileFrom(ctx, p.TextDocument.URI, p.Position, s.resolveRanked)
	if !cf.ok {
		return cf, nil, nil
	}
	opts := s.completionSnippetOptions()
	pathsCut := false
	if ws := s.workspace(); ws != nil {
		opts.ImportPaths = func() []string {
			paths, ok := s.importablePaths(ctx, ws)
			pathsCut = !ok
			return paths
		}
		opts.Deprecated = s.deprecatedLookup(ctx, ws)
	}
	list, err := langfeat.CompletionWithOptions(ctx, cf.cp, cf.text, cf.path, cf.offset, opts)
	if errors.Is(err, langfeat.ErrNeedsWholePackage) {
		s.countWholeRetry(cf.path)
		if cf = s.checkedFile(ctx, p.TextDocument.URI, p.Position); !cf.ok {
			return cf, nil, nil
		}
		list, err = langfeat.CompletionWithOptions(ctx, cf.cp, cf.text, cf.path, cf.offset, opts)
	}
	if err != nil {
		if ctx.Err() != nil {
			return cf, nil, ctx.Err()
		}
		s.logger.Printf("server: completion %s: %v", cf.path, err)
		return cf, nil, nil
	}
	list.IsIncomplete = list.IsIncomplete || pathsCut
	return cf, list, nil
}

// lacksTypes reports whether items, the candidates at cf, show a type the
// check does not know, or are the members of one and so missing altogether.
func lacksTypes(cf checkedFileResult, items []langfeat.CompletionItem) bool {
	if len(items) == 0 {
		return langfeat.CompletesMembers(cf.cp, cf.text, cf.path, cf.offset)
	}
	return slices.ContainsFunc(items, func(it langfeat.CompletionItem) bool { return langfeat.MentionsUnknownType(it.Detail) })
}

// toProtocolCompletion converts items, whose text replaces list's ranges, to
// the shape the client accepts.
func (s *Server) toProtocolCompletion(text []byte, list *langfeat.CompletionList, items []langfeat.CompletionItem) []protocol.CompletionItem {
	client := s.completionClientOf()
	insert, insertOK := offsetRangeToLSP(text, list.Insert.StartOffset, list.Insert.EndOffset)
	replace, replaceOK := offsetRangeToLSP(text, list.Replace.StartOffset, list.Replace.EndOffset)
	// LSP requires both ranges to lie on the cursor's line.
	replaceOK = replaceOK && insertOK && replace.Start.Line == insert.End.Line

	out := make([]protocol.CompletionItem, len(items))
	for i := range items {
		it := &items[i]
		item := protocol.CompletionItem{
			Label:               it.Label,
			Kind:                completionItemKind(it.Kind),
			Detail:              protocol.NewOptional(it.Detail),
			SortText:            protocol.NewOptional(it.SortText),
			AdditionalTextEdits: additionalTextEdits(text, it.AdditionalTextEdits),
		}
		newText := it.InsertText
		if newText == "" {
			newText = it.Label
		}
		switch {
		case replaceOK && client.insertReplace:
			item.TextEdit = &protocol.InsertReplaceEdit{NewText: newText, Insert: insert, Replace: replace}
		case insertOK:
			item.TextEdit = &protocol.TextEdit{Range: insert, NewText: newText}
		}
		if it.Snippet {
			item.InsertTextFormat = protocol.InsertTextFormatSnippet
		}
		if it.FilterText != "" {
			item.FilterText = protocol.NewOptional(it.FilterText)
		}
		if it.Preselect && client.preselect {
			item.Preselect = protocol.NewOptional(true)
		}
		if it.Deprecated {
			switch {
			case client.deprecatedTag:
				item.Tags = []protocol.CompletionItemTag{protocol.CompletionItemTagDeprecated}
			case client.deprecated:
				item.Deprecated = protocol.NewOptional(true) //nolint:staticcheck // the only form such a client reads
			}
		}
		out[i] = item
	}
	return out
}
