package server

import (
	"context"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
)

// joinedChecks is how many times more a package is asked for after the index
// opened: the first may join a check begun before that, partial still.
const joinedChecks = 2

// untilKnown calls answer, which reports whether it lacks what only the index
// can tell, again each time the index being built may have told it, until it
// lacks nothing or no index is coming. It fails only when ctx ends a wait.
//
// It only answers earlier: what answer knows without the index is what it would
// know with it, so a query waits, by view, for what it cannot answer alone.
func (s *Server) untilKnown(ctx context.Context, answer func() (unknown bool)) error {
	joined := joinedChecks
	for answer() {
		switch {
		case s.status.state().coming():
			if _, _, err := s.view(ctx, needIndex); err != nil {
				return err
			}
		case s.gateLifted() && joined > 0:
			joined--
		default:
			return nil
		}
	}
	return nil
}

// onIdentifier reports whether pos in u is on an identifier, so that finding
// nothing there may be for want of the index.
func (s *Server) onIdentifier(ctx context.Context, u uri.URI, pos protocol.Position) bool {
	cf := s.identifierInFile(ctx, u, pos)
	return cf.ok && langfeat.OnIdentifier(cf.cp, cf.path, cf.offset)
}
