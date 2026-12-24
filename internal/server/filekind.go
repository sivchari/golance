package server

// This file tells the documents an editor attaches the server to apart. Only
// Go source reaches the check engine and the Go features; every other kind is
// answered on its own terms.

import (
	"context"
	"encoding/json"
	"path/filepath"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/rpc"
)

// fileKind is what a document holds.
type fileKind uint8

const (
	// kindOther is a document the server has nothing to say about.
	kindOther fileKind = iota
	kindGo
	kindMod
	kindWork
	kindSum
	kindTmpl
)

const goSumFile = "go.sum"

// languageKinds are the language ids editors send, gopls's plus the Neovim
// and Vim file type names.
var languageKinds = map[string]fileKind{
	"go":      kindGo,
	"go.mod":  kindMod,
	"gomod":   kindMod,
	"go.work": kindWork,
	"gowork":  kindWork,
	"go.sum":  kindSum,
	"gosum":   kindSum,
	"gotmpl":  kindTmpl,
	"tmpl":    kindTmpl,
}

// classifyDocument returns the kind of the document at path opened as
// languageID, which is "" for a file that is not open. A known language id
// wins over the file name.
func classifyDocument(languageID, path string) fileKind {
	if kind, ok := languageKinds[languageID]; ok {
		return kind
	}
	switch filepath.Base(path) {
	case goModFile:
		return kindMod
	case goWorkFile:
		return kindWork
	case goSumFile, goWorkFile + ".sum":
		return kindSum
	}
	if filepath.Ext(path) == ".go" {
		return kindGo
	}
	return kindOther
}

// kindOf returns the kind of the document at path.
func (s *Server) kindOf(path string) fileKind {
	var languageID string
	if s.overlay != nil {
		languageID = s.overlay.LanguageID(path)
	}
	return classifyDocument(languageID, path)
}

// forDocument returns h run by the session owning the request's document if
// that is Go source, and otherwise the answer for its kind of document.
func (s *Server) forDocument(method string, h sessionRequest) rpc.RequestHandler {
	return func(ctx context.Context, params json.RawMessage) (any, error) {
		sess := s.route(params)
		if path := documentPath(params); path != "" {
			if kind := sess.kindOf(path); kind != kindGo {
				return sess.answerOtherDocument(ctx, kind, method, params)
			}
		}
		return h(sess, ctx, params)
	}
}

// answerOtherDocument answers method for a document of kind, which is not Go
// source.
func (s *Server) answerOtherDocument(_ context.Context, _ fileKind, method string, _ json.RawMessage) (any, error) {
	return noResult(method), nil
}

// noResult is the answer of a request with nothing to report.
func noResult(method string) any {
	switch method {
	case protocol.MethodTextDocumentSemanticTokensFull, protocol.MethodTextDocumentSemanticTokensRange:
		return &protocol.SemanticTokens{Data: []uint32{}}
	}
	return nil
}
