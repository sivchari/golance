package server

// This file holds the queries that only the index can answer until there is
// one, so that none of them fails for having been asked too early.

import (
	"context"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/xref"
	"go.lsp.dev/protocol"
)

// awaitIndex holds a query until s has its index, or none is coming: the
// workspace failed to load, or the build ended without one. It fails only when
// ctx, or s itself, ends the wait. A query waiting here occupies no worker.
func (s *Server) awaitIndex(ctx context.Context) error {
	for s.idx.Load() == nil {
		// Before the workspace is loaded nothing has begun, so there would be
		// nothing to wait for.
		if s.workspace() == nil && s.wsReady != nil {
			if err := s.whileServing(ctx, func(ctx context.Context) error {
				s.waitWorkspace(ctx)
				return ctx.Err()
			}); err != nil {
				return err
			}
		}
		gate := &s.indexBuild
		if s.warmOpen.underWay() {
			gate = &s.warmOpen
		}
		if !gate.underWay() {
			return nil
		}
		if err := s.whileServing(ctx, gate.wait); err != nil {
			return err
		}
	}
	return nil
}

// whileServing calls wait with a context that ctx or the end of s cancels: a
// request's own context outlives the connection until the drain gives it up.
func (s *Server) whileServing(ctx context.Context, wait func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.ctx != nil || s.rpc != nil {
		defer context.AfterFunc(s.context(), cancel)()
	}
	return wait(ctx)
}

// awaitIndexes is awaitIndex for every loaded module, for a query whose answer
// spans them.
func (s *Server) awaitIndexes(ctx context.Context) error {
	for _, session := range s.sessions() {
		if err := session.awaitIndex(ctx); err != nil {
			return err
		}
	}
	return nil
}

// awaitImportCandidates holds a listing of the fixes for diags until the index
// can say which packages declare a name one of them reports undefined.
func (s *Server) awaitImportCandidates(ctx context.Context, diags []protocol.Diagnostic) error {
	if !slices.ContainsFunc(diags, func(d protocol.Diagnostic) bool {
		msg, ok := diagnosticMessage(&d)
		return ok && strings.HasPrefix(msg, "undefined: ")
	}) {
		return nil
	}
	return s.awaitIndex(ctx)
}

// declaringResolver is the resolver to ask where pkgPath declares something.
// Only the index can tell for a package of the workspace, so that one is waited
// for; a dependency's is read from its source meanwhile.
func (s *Server) declaringResolver(ctx context.Context, pkgPath string) (*xref.Resolver, bool) {
	if s.isRootPackage(pkgPath) {
		return s.awaitResolver(ctx)
	}
	return s.resolverOrWarn(ctx)
}

// awaitResolver is resolverOrWarn for a query that has nothing to answer with
// until there is an index.
func (s *Server) awaitResolver(ctx context.Context) (*xref.Resolver, bool) {
	if s.awaitIndex(ctx) != nil {
		return nil, false
	}
	return s.resolverOrWarn(ctx)
}
