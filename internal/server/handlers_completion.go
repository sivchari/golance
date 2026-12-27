package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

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

// completionPreferences is what the user's settings say about completion,
// under gopls's names. A nil field is unset.
type completionPreferences struct {
	usePlaceholders *bool
	postfix         *bool // "experimentalPostfixCompletions"
}

// setCompletionPreferences replaces the completion settings; nil restores a
// setting's default. Whatever reads configuration, at any time, applies it
// here.
func (s *Server) setCompletionPreferences(usePlaceholders, postfix *bool) {
	s.completionPrefs.Store(&completionPreferences{usePlaceholders: usePlaceholders, postfix: postfix})
}

// read takes the settings of one object of a configuration, leaving alone
// what it does not mention.
func (p *completionPreferences) read(section map[string]json.RawMessage) {
	for key, raw := range section {
		var value bool
		if json.Unmarshal(raw, &value) != nil {
			continue
		}
		// gopls also accepts hierarchical names such as "ui.completion.usePlaceholders".
		switch key[strings.LastIndex(key, ".")+1:] {
		case "usePlaceholders":
			p.usePlaceholders = &value
		case "experimentalPostfixCompletions":
			p.postfix = &value
		}
	}
}

// initialCompletionPreferences reads initializationOptions, in either the
// flat form or the {"gopls": {...}} one, whose keys win.
func initialCompletionPreferences(options protocol.LSPAny) completionPreferences {
	var prefs completionPreferences
	var top, section map[string]json.RawMessage
	// Anything but an object holds no setting.
	if json.Unmarshal(options, &top) != nil {
		return prefs
	}
	prefs.read(top)
	if json.Unmarshal(top["gopls"], &section) == nil {
		prefs.read(section)
	}
	return prefs
}

// setCompletionClient records from an initialize request how completion
// items must be shaped for this client.
func (s *Server) setCompletionClient(p *protocol.InitializeParams) {
	prefs := initialCompletionPreferences(p.InitializationOptions)
	s.setCompletionPreferences(prefs.usePlaceholders, prefs.postfix)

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
// and the user's settings determine. Placeholders are off and postfix
// snippets on by default, as in gopls.
func (s *Server) completionSnippetOptions() langfeat.CompletionOptions {
	opts := langfeat.CompletionOptions{Snippets: s.completionClientOf().snippets, Postfix: true}
	if prefs := s.primary().completionPrefs.Load(); prefs != nil {
		opts.Placeholders = isTrue(prefs.usePlaceholders)
		opts.Postfix = prefs.postfix == nil || *prefs.postfix
	}
	return opts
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

// completionCandidates returns what the checked package of p's file offers at
// p, nil where there is nothing to complete against. It fails only when ctx
// ends.
func (s *Server) completionCandidates(ctx context.Context, p *protocol.CompletionParams) (checkedFileResult, *langfeat.CompletionList, error) {
	cf := s.checkedFileFrom(ctx, p.TextDocument.URI, p.Position, s.resolveFile)
	if !cf.ok {
		return cf, nil, nil
	}
	opts := s.completionSnippetOptions()
	opts.Usage = &s.usage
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

// completionEdit returns what makes the edit of an item out of its text, or
// nil if the ranges cannot be told. A client that takes one range gets the
// whole identifier, as gopls gives it.
func completionEdit(insert, replace protocol.Range, insertOK, replaceOK, insertReplace bool) func(string) protocol.CompletionItemTextEdit {
	switch {
	case replaceOK && insertReplace:
		return func(text string) protocol.CompletionItemTextEdit {
			return &protocol.InsertReplaceEdit{NewText: text, Insert: insert, Replace: replace}
		}
	case insertOK:
		single := insert
		if replaceOK {
			single = replace
		}
		return func(text string) protocol.CompletionItemTextEdit {
			return &protocol.TextEdit{Range: single, NewText: text}
		}
	}
	return nil
}

// toProtocolCompletion converts items, whose text replaces list's ranges, to
// the shape the client accepts.
func (s *Server) toProtocolCompletion(text []byte, list *langfeat.CompletionList, items []langfeat.CompletionItem) []protocol.CompletionItem {
	client := s.completionClientOf()
	insert, insertOK := offsetRangeToLSP(text, list.Insert.StartOffset, list.Insert.EndOffset)
	replace, replaceOK := offsetRangeToLSP(text, list.Replace.StartOffset, list.Replace.EndOffset)
	// LSP requires both ranges to lie on the cursor's line.
	replaceOK = replaceOK && insertOK && replace.Start.Line == insert.End.Line
	edit := completionEdit(insert, replace, insertOK, replaceOK, client.insertReplace)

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
		if edit != nil {
			item.TextEdit = edit(newText)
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
