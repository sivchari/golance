package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/xref"
)

// wipeFacts deletes every blob from idx's CAS (via GCAged with maxAge=0, an
// age-only sweep that ignores liveness -- see (*store.CAS).GCAged's doc),
// leaving every package's own store.UnitPointer recorded in db but its
// facts blob missing from the CAS: a genuine facts-read failure
// (store.ErrNotFound, wrapped) distinct from both a canceled context and
// resolveAt's own "no symbol at this position" miss (xref.ErrNoSymbolAt),
// for pinning handleReferences/handleImplementation's error classification.
func wipeFacts(t *testing.T, s *Server) {
	t.Helper()
	idx := s.idx.Load()
	if idx == nil {
		t.Fatal("wipeFacts: no index loaded")
	}
	if _, err := idx.cas.GCAged(time.Now().Add(365*24*time.Hour), 0); err != nil {
		t.Fatalf("GCAged: %v", err)
	}
}

// xrefRequestsAt are the references and implementation requests at a position.
func xrefRequestsAt(t *testing.T, s *Server, at protocol.TextDocumentPositionParams) map[string]serverRequest {
	t.Helper()
	return map[string]serverRequest{
		"references":     requestOf(t, s.handleReferences, &protocol.ReferenceParams{TextDocumentPositionParams: at}),
		"implementation": requestOf(t, s.handleImplementation, &protocol.ImplementationParams{TextDocumentPositionParams: at}),
	}
}

// A canceled request and a failure to read the facts reach the client as
// errors, not as an empty answer.
func TestXrefRequests_Errors(t *testing.T) {
	for _, tt := range []struct {
		name string
		// wiped loses the facts; the request is canceled otherwise.
		wiped bool
	}{
		{"canceled", false},
		{"facts cannot be read", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _, root := newTestServer(t)
			file := callhFile(t, root)
			at := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     callhPos(t, file, "Greeter", 1),
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.wiped {
				wipeFacts(t, s)
			} else {
				cancel()
			}

			for method, request := range xrefRequestsAt(t, s, at) {
				result, err := request(ctx)
				if result != nil || err == nil || errors.Is(err, context.Canceled) == tt.wiped || errors.Is(err, xref.ErrNoSymbolAt) {
					t.Errorf("%s = %#v, %v, want no result and the error", method, result, err)
				}
			}
		})
	}
}

// A position naming no symbol is answered with nothing, not with an error.
func TestXrefRequests_NoSymbolHere(t *testing.T) {
	s, _, root := newTestServer(t)
	// The file starts with a doc comment.
	at := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(callhFile(t, root))}}

	for method, request := range xrefRequestsAt(t, s, at) {
		result, err := request(t.Context())
		if locs, ok := result.(protocol.LocationSlice); err != nil || !ok || len(locs) != 0 {
			t.Errorf("%s = %#v, %v, want an empty LocationSlice", method, result, err)
		}
	}
}
