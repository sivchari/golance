package server

// This file is the one way a request waits for the workspace and the index, so
// that none of them is answered differently for having been asked too early.

import (
	"context"

	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/xref"
)

// view returns s's workspace and index once what n asks for is there or is not
// coming, either being nil in the latter case. It fails only when ctx, or s
// itself, ends the wait. A request waiting here occupies no worker.
func (s *Server) view(ctx context.Context, n need) (*workspace, *indexState, error) {
	var at arrival
	for {
		changed := s.lacking(n, &at)
		if changed == nil {
			return s.workspace(), s.idx.Load(), nil
		}
		// A request's own context outlives the connection until the drain
		// gives it up.
		var ended <-chan struct{}
		if s.ctx != nil || s.rpc != nil {
			ended = s.context().Done()
		}
		var err error
		// The wait is a phase of its own, or a slow request's log line would
		// lay it on the work done before it.
		timer := phaseTimerFrom(ctx)
		timer.enter("index.wait")
		rpc.Await(ctx, func() {
			select {
			case <-changed:
			case <-ctx.Done():
				err = ctx.Err()
			case <-ended:
				err = context.Canceled
			}
		})
		timer.enter("")
		if err != nil {
			return s.workspace(), nil, err
		}
	}
}

// lacking returns the channel closed at the next change if something n asks for
// is still coming to a query that arrived at at, nil once it is here or is not
// coming.
func (s *Server) lacking(n need, at *arrival) <-chan struct{} {
	st := &s.status
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.comingLocked(n, at, s.workspace() != nil, s.idx.Load() != nil) {
		return nil
	}
	if st.changed == nil {
		st.changed = make(chan struct{})
	}
	return st.changed
}

// waitWorkspace is view for a request that needs only the workspace, nil if
// none is coming or ctx ended the wait.
func (s *Server) waitWorkspace(ctx context.Context) *workspace {
	ws, _, _ := s.view(ctx, needWorkspace)
	return ws
}

// awaitIndexes is view for every loaded module, for a query whose answer spans
// them. A module whose index is not coming holds nothing back.
func (s *Server) awaitIndexes(ctx context.Context, n need) error {
	for _, session := range s.sessions() {
		if _, _, err := session.view(ctx, n); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// resolverFor returns the resolver of the index once what n asks for is there,
// ok=false if there is none. The client is told once per index that it is not
// there, by window/logMessage, which blocks no editor.
func (s *Server) resolverFor(ctx context.Context, n need) (*xref.Resolver, bool) {
	_, idx, err := s.view(ctx, n)
	if err != nil {
		return nil, false
	}
	if idx == nil {
		if s.status.notice() {
			s.logMessage("golance: the workspace index is still building; cross-reference queries wait until it completes")
		}
		return nil, false
	}
	return idx.resolver, true
}

// declaringResolver is the resolver to ask where pkgPath declares something.
// Only the index can tell for a package of the workspace, so that one is waited
// for; a dependency's is read from its source meanwhile.
func (s *Server) declaringResolver(ctx context.Context, pkgPath string) (*xref.Resolver, bool) {
	if s.isRootPackage(pkgPath) {
		return s.resolverFor(ctx, needIndex)
	}
	return s.resolverFor(ctx, needOpened)
}
