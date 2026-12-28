package langfeat

// UnimportedSymbol is an exported member of a package known only from its
// source, without type information.
type UnimportedSymbol struct {
	Name   string
	Kind   CompletionKind
	Detail string
	// TypeArgs names the type parameters a call of the function must write
	// out, and Params lists its parameters.
	TypeArgs, Params []string
	Deprecated       bool
}

// UnimportedSymbolItems is UnimportedMemberItems for a package described by
// its symbols: those matching prefix, each importing candidate's path, with
// functions written as calls where opts and the text after offset allow it.
func UnimportedSymbolItems(file string, text []byte, offset int, prefix string, candidate UnimportedPackageCandidate, symbols []UnimportedSymbol, opts CompletionOptions) []CompletionItem {
	edit, err := importInsertEdit(file, text, opts.Local, candidate.Name, candidate.ImportPath)
	if err != nil {
		return nil
	}
	after := &completer{text: text, identEnd: scanIdentForward(text, offset)}
	calls := opts.Snippets && !opts.BareCalls && !after.followedByParen()
	items := make([]CompletionItem, 0, len(symbols))
	for i := range symbols {
		symbol := &symbols[i]
		item := CompletionItem{
			Label:               symbol.Name,
			Kind:                symbol.Kind,
			Detail:              symbol.Detail,
			Deprecated:          symbol.Deprecated,
			AdditionalTextEdits: []Edit{edit},
		}
		if calls && symbol.Kind == KindFunc {
			typeArgs := symbol.TypeArgs
			if after.followedByBracket() {
				typeArgs = nil
			}
			item.InsertText = writeCall(symbol.Name, typeArgs, symbol.Params, opts.Placeholders)
			item.Snippet = true
		}
		items = append(items, item)
	}
	return filterAndRankBase(items, prefix, rankUnimported, rankUnimportedFuzzy)
}
