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
	"go":       kindGo,
	goModFile:  kindMod,
	"gomod":    kindMod,
	goWorkFile: kindWork,
	"gowork":   kindWork,
	goSumFile:  kindSum,
	"gosum":    kindSum,
	"gotmpl":   kindTmpl,
	"tmpl":     kindTmpl,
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
	if _, known := languageKinds[languageID]; !known && s.hasTemplateExtension(path) {
		return kindTmpl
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
				return sess.answerOtherDocument(ctx, kind, method, path, params)
			}
		}
		return h(sess, ctx, params)
	}
}

// answerOtherDocument answers method for the document at path, of kind,
// which is not Go source.
func (s *Server) answerOtherDocument(ctx context.Context, kind fileKind, method, path string, params json.RawMessage) (any, error) {
	if kind == kindSum || kind == kindOther {
		return noResult(method), nil
	}
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return noResult(method), nil //nolint:nilerr // a document that cannot be read has no answer
	}
	switch kind {
	case kindMod:
		return s.answerMod(ctx, method, &modRequest{path: path, text: text, params: params})
	case kindWork:
		return s.answerWork(method, &modRequest{path: path, text: text, params: params})
	case kindTmpl:
		return s.answerTemplate(ctx, method, path, text, params)
	}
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
