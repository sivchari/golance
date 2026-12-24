package server

import (
	"context"
	"encoding/json"
	"slices"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/langfeat"
)

// completionClient is what the client declared about completion at
// initialize.
type completionClient struct {
	snippets      bool
	placeholders  bool
	noPostfix     bool
	insertReplace bool
	deprecatedTag bool
	deprecated    bool
	preselect     bool
}

// completionSettings is the completion part of the initializationOptions
// golance reads, under gopls's setting names.
type completionSettings struct {
	UsePlaceholders            *bool `json:"usePlaceholders"`
	ExperimentalPostfixEnabled *bool `json:"experimentalPostfixCompletions"`
}

// setCompletionClient records from an initialize request how completion
// items must be shaped for this client.
func (s *Server) setCompletionClient(p *protocol.InitializeParams) {
	client := completionClient{placeholders: true}
	var settings completionSettings
	if len(p.InitializationOptions) > 0 {
		if err := protocol.Unmarshal(p.InitializationOptions, &settings); err != nil {
			s.logger.Printf("server: completion settings: %v", err)
		}
	}
	if settings.UsePlaceholders != nil {
		client.placeholders = *settings.UsePlaceholders
	}
	client.noPostfix = settings.ExperimentalPostfixEnabled != nil && !*settings.ExperimentalPostfixEnabled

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
	if c := s.completionClient.Load(); c != nil {
		return *c
	}
	return completionClient{}
}

// completionSnippetOptions returns the options the client's capabilities
// alone determine.
func (s *Server) completionSnippetOptions() langfeat.CompletionOptions {
	client := s.completionClientOf()
	return langfeat.CompletionOptions{
		Snippets:     client.snippets,
		Placeholders: client.placeholders,
		Postfix:      !client.noPostfix,
	}
}

func (s *Server) completionOptions(ctx context.Context) langfeat.CompletionOptions {
	opts := s.completionSnippetOptions()
	if ws := s.workspace(); ws != nil {
		opts.ImportPaths = func() []string { return s.importablePaths(ws) }
		opts.Deprecated = s.deprecatedLookup(ctx, ws)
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
	cf := s.checkedFile(ctx, p.TextDocument.URI, p.Position)
	if !cf.ok {
		return protocol.CompletionItemSlice(nil), nil
	}
	opts := s.completionOptions(ctx)
	list, err := langfeat.CompletionWithOptions(ctx, cf.cp, cf.text, cf.path, cf.offset, opts)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.logger.Printf("server: completion %s: %v", cf.path, err)
		return protocol.CompletionItemSlice(nil), nil
	}
	items := list.Items
	if list.Unimported {
		found := len(items)
		items = s.appendUnimportedCompletions(cf, items)
		list.IsIncomplete = list.IsIncomplete || unimportedPackagesCapped(items[found:])
	}
	out := s.toProtocolCompletion(cf.text, list, items)
	if list.IsIncomplete {
		return &protocol.CompletionList{IsIncomplete: true, Items: out}, nil
	}
	return protocol.CompletionItemSlice(out), nil
}

// unimportedPackagesCapped reports whether added, the unimported candidates
// of a response, hold as many packages as are ever offered, so that typing
// further may reveal others.
func unimportedPackagesCapped(added []langfeat.CompletionItem) bool {
	packages := 0
	for i := range added {
		if added[i].Kind == langfeat.KindPackage {
			packages++
		}
	}
	return packages >= maxUnimportedPackages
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
