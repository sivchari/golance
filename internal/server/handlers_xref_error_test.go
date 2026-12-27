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

// A canceled request and a failure to read the facts reach the client as
// errors, not as an empty answer, which a position naming no symbol does get.
func TestXrefRequests_ErrorClassification(t *testing.T) {
	for _, method := range []string{"references", "implementation"} {
		for _, tt := range []struct {
			name            string
			canceled, wiped bool
			noSymbol        bool
		}{
			{name: "canceled", canceled: true},
			{name: "facts cannot be read", wiped: true},
			{name: "no symbol here", noSymbol: true},
		} {
			t.Run(method+"/"+tt.name, func(t *testing.T) {
				s, _, root := newTestServer(t)
				file := callhFile(t, root)
				at := protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     callhPos(t, file, "Add", 1),
				}
				if tt.noSymbol {
					// The file starts with a doc comment.
					at.Position = protocol.Position{}
				}
				if tt.wiped {
					wipeFacts(t, s)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.canceled {
					cancel()
				}
				request := requestOf(t, s.handleReferences, &protocol.ReferenceParams{TextDocumentPositionParams: at})
				if method == "implementation" {
					request = requestOf(t, s.handleImplementation, &protocol.ImplementationParams{TextDocumentPositionParams: at})
				}

				result, err := request(ctx)
				if tt.noSymbol {
					if locs, ok := result.(protocol.LocationSlice); err != nil || !ok || len(locs) != 0 {
						t.Errorf("result = %#v, %v, want an empty LocationSlice", result, err)
					}
					return
				}
				if result != nil || err == nil {
					t.Fatalf("result = %#v, %v, want an error and no result", result, err)
				}
				if errors.Is(err, context.Canceled) != tt.canceled || errors.Is(err, xref.ErrNoSymbolAt) {
					t.Errorf("error = %v", err)
				}
			})
		}
	}
}
