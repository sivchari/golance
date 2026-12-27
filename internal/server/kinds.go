package server

import (
	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/langfeat"
)

// completionItemKind maps a langfeat.CompletionKind to its LSP equivalent.
func completionItemKind(k langfeat.CompletionKind) protocol.CompletionItemKind {
	switch k {
	case langfeat.KindFunc:
		return protocol.CompletionItemKindFunction
	case langfeat.KindMethod:
		return protocol.CompletionItemKindMethod
	case langfeat.KindField:
		return protocol.CompletionItemKindField
	case langfeat.KindVar:
		return protocol.CompletionItemKindVariable
	case langfeat.KindConst:
		return protocol.CompletionItemKindConstant
	case langfeat.KindType:
		return protocol.CompletionItemKindStruct
	case langfeat.KindPackage:
		return protocol.CompletionItemKindModule
	case langfeat.KindKeyword:
		return protocol.CompletionItemKindKeyword
	case langfeat.KindSnippet:
		return protocol.CompletionItemKindSnippet
	default:
		return protocol.CompletionItemKindText
	}
}

// documentSymbolKind maps a langfeat.SymbolKind to its LSP equivalent.
func documentSymbolKind(k langfeat.SymbolKind) protocol.SymbolKind {
	switch k {
	case langfeat.SymbolFunc:
		return protocol.SymbolKindFunction
	case langfeat.SymbolMethod:
		return protocol.SymbolKindMethod
	case langfeat.SymbolType:
		return protocol.SymbolKindStruct
	case langfeat.SymbolInterface:
		return protocol.SymbolKindInterface
	case langfeat.SymbolVar:
		return protocol.SymbolKindVariable
	case langfeat.SymbolConst:
		return protocol.SymbolKindConstant
	case langfeat.SymbolField:
		return protocol.SymbolKindField
	case langfeat.SymbolClass:
		return protocol.SymbolKindClass
	default:
		return protocol.SymbolKindVariable
	}
}
