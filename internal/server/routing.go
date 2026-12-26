package server

// This file sends each message to the session owning the document it names.

import (
	"context"
	"encoding/json"
	"path/filepath"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rpc"
)

type (
	// sessionRequest is a request handler of whichever session it is given.
	sessionRequest func(*Server, context.Context, json.RawMessage) (any, error)
	// sessionNotification is sessionRequest for a notification.
	sessionNotification func(*Server, context.Context, json.RawMessage) error
)

// documentPath returns the file the params of a request are about: its text
// document, hierarchy item, completion data or command argument. It returns
// "" if they name none. A directory is returned with a trailing separator.
func documentPath(params json.RawMessage) string {
	type document struct {
		URI uri.URI `json:"uri"`
	}
	var p struct {
		TextDocument document `json:"textDocument"`
		Item         document `json:"item"`
		Data         struct {
			File string
			URI  uri.URI `json:"uri"`
		} `json:"data"`
		Arguments []struct {
			URI  uri.URI   `json:"uri"`
			Dir  uri.URI   `json:"dir"`
			URIs []uri.URI `json:"uris"`
		} `json:"arguments"`
	}
	// A field of another shape is left empty; the handler reports bad params.
	_ = json.Unmarshal(params, &p)
	switch {
	case p.TextDocument.URI != "":
		return pathOfURI(p.TextDocument.URI)
	case p.Item.URI != "":
		return pathOfURI(p.Item.URI)
	case p.Data.File != "":
		return p.Data.File
	case p.Data.URI != "":
		return pathOfURI(p.Data.URI)
	}
	for _, a := range p.Arguments {
		if len(a.URIs) > 0 {
			a.URI = a.URIs[0]
		}
		if path := pathOfURI(a.URI); path != "" {
			return path
		}
		if dir := pathOfURI(a.Dir); dir != "" {
			return dir + string(filepath.Separator)
		}
	}
	return ""
}

// route returns the session answering a request with params.
func (s *Server) route(params json.RawMessage) *Server {
	if s.set == nil || s.set.single() {
		return s
	}
	path := documentPath(params)
	if path == "" {
		return s
	}
	return s.set.sessionFor(path)
}

// routed returns h run by the session owning the request's document.
func (s *Server) routed(h sessionRequest) rpc.RequestHandler {
	return func(ctx context.Context, params json.RawMessage) (any, error) {
		return h(s.route(params), ctx, params)
	}
}

// handleRoutedDidOpen opens the document in the session owning it, loading
// that session's module if this is its first open file.
func (s *Server) handleRoutedDidOpen(ctx context.Context, params json.RawMessage) error {
	path := documentPath(params)
	if s.set == nil || path == "" {
		return s.handleDidOpen(ctx, params)
	}
	sess := s.set.open(path)
	if err := sess.handleDidOpen(ctx, params); err != nil {
		return err
	}
	// Opening a buffer that matches disk changes nothing for anyone else.
	if _, _, hash, open := s.overlay.Get(uri.File(path)); open && differsFromDisk(path, hash) {
		s.propagate(sess, path)
	}
	return nil
}

// routedDocument returns h run by the session the document is open in,
// followed by the propagation of the document's content to the others.
func (s *Server) routedDocument(h sessionNotification) rpc.NotificationHandler {
	return func(ctx context.Context, params json.RawMessage) error {
		path := documentPath(params)
		if s.set == nil || path == "" {
			return h(s, ctx, params)
		}
		sess := s.set.sessionFor(path)
		if err := h(sess, ctx, params); err != nil {
			return err
		}
		s.propagate(sess, path)
		return nil
	}
}

// handleRoutedDidClose closes the document and lets its session be released
// once it has no open document left.
func (s *Server) handleRoutedDidClose(ctx context.Context, params json.RawMessage) error {
	path := documentPath(params)
	if s.set == nil || path == "" {
		return s.handleDidClose(ctx, params)
	}
	sess := s.set.sessionFor(path)
	_, _, hash, open := s.overlay.Get(uri.File(path))
	if err := sess.handleDidClose(ctx, params); err != nil {
		return err
	}
	s.set.close(path)
	// A buffer that differed from disk was visible to other sessions.
	if open && differsFromDisk(path, hash) {
		s.propagate(sess, path)
	}
	return nil
}
