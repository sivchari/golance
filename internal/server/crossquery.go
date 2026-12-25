package server

// This file answers cross-reference queries over several sessions: a symbol
// of a package one module takes from another's directory is used in both, and
// each module's facts index only records its own uses. The session the query
// starts in names the symbol, the one declaring its package describes it, and
// every session having that package contributes what it recorded. gopls
// answers from a single view and so reports less.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/xref"
)

// workspaceSymbolLimit bounds a workspace/symbol answer merged from several
// sessions, as each index bounds its own.
const workspaceSymbolLimit = 100

// symbolSpan is where a symbol's package is loaded.
type symbolSpan struct {
	sym xref.Symbol
	// declaring is the session whose index has the declaration, nil if none
	// of the loaded ones does; decl is where it is.
	declaring *Server
	decl      xref.Location
	// sessions have the symbol's package, from the same directory, and an
	// index to query.
	sessions []*Server
	// related are sessions plus those sharing a module with the declaring
	// one, where an interface or implementation of the symbol may be.
	related []*Server
}

// resolver returns s's cross-reference resolver, or nil until its index is
// ready.
func (s *Server) resolver() *xref.Resolver {
	if idx := s.idx.Load(); idx != nil {
		return idx.resolver
	}
	return nil
}

// spanOf locates the symbol at (path, line, col), as resolved by s. ok is
// false if there is nothing to span: s is the only session, or there is no
// symbol there.
func (s *Server) spanOf(ctx context.Context, resolver *xref.Resolver, path string, line, col int) (span symbolSpan, ok bool, err error) {
	sym, dir, ok, err := s.symbolAt(ctx, resolver, path, line, col)
	if err != nil || !ok {
		return symbolSpan{}, false, err
	}
	span.sym = sym
	sessions := s.sessions()
	for _, other := range sessions {
		if err := span.join(ctx, other, sym.PkgPath, dir); err != nil {
			return symbolSpan{}, false, err
		}
	}
	span.related = slices.Clone(span.sessions)
	if span.declaring == nil {
		return span, true, nil
	}
	for _, other := range sessions {
		if !slices.Contains(span.sessions, other) && sharesModule(span.declaring, other) {
			span.related = append(span.related, other)
		}
	}
	return span, true, nil
}

// symbolAt returns the symbol at (path, line, col) and the directory s takes
// its package from, ok=false if s is the only session or there is none.
func (s *Server) symbolAt(ctx context.Context, resolver *xref.Resolver, path string, line, col int) (sym xref.Symbol, dir string, ok bool, err error) {
	if s.set == nil || s.set.single() {
		return xref.Symbol{}, "", false, nil
	}
	sym, err = resolver.SymbolAt(ctx, path, line, col)
	if errors.Is(err, xref.ErrNoSymbolAt) {
		return xref.Symbol{}, "", false, nil
	}
	ws := s.workspace()
	if err != nil || ws == nil {
		return xref.Symbol{}, "", false, err
	}
	pkg, ok := ws.snap.Package(sym.PkgPath)
	if !ok {
		return xref.Symbol{}, "", false, nil
	}
	return sym, pkg.Dir, true, nil
}

// join adds s to span if it has pkgPath from dir, and takes the declaration
// from it if it is the first to index that package.
func (span *symbolSpan) join(ctx context.Context, s *Server, pkgPath, dir string) error {
	ws, resolver := s.workspace(), s.resolver()
	if ws == nil || resolver == nil {
		return nil
	}
	pkg, ok := ws.snap.Package(pkgPath)
	if !ok || pkg.Dir != dir {
		return nil
	}
	span.sessions = append(span.sessions, s)
	if !pkg.Root || span.declaring != nil {
		return nil
	}
	described, loc, found, err := resolver.Declaration(ctx, span.sym)
	if err != nil || !found {
		return err
	}
	span.sym, span.decl, span.declaring = described, loc, s
	return nil
}

// sharesModule reports whether one of a and b has, from the same directory, a
// package the other loaded as its own: one module depends on the other. Both
// must have an index to query.
func sharesModule(a, b *Server) bool {
	aws, bws := a.workspace(), b.workspace()
	if aws == nil || bws == nil || a.resolver() == nil || b.resolver() == nil {
		return false
	}
	for path, pkg := range aws.snap.Packages {
		if other, ok := bws.snap.Packages[path]; ok && other.Dir == pkg.Dir && (pkg.Root || other.Root) {
			return true
		}
	}
	return false
}

// wanted returns the symbols whose uses are references to span's: itself and,
// for a method, the methods matching it through an interface in any session.
func (span *symbolSpan) wanted(ctx context.Context) ([]xref.Symbol, error) {
	wanted := []xref.Symbol{span.sym}
	if span.declaring == nil || span.sym.Kind != index.KindMethod {
		return wanted, nil
	}
	declaring := span.declaring.resolver()
	own, err := declaring.Corresponding(ctx, span.sym)
	if err != nil {
		return nil, err
	}
	wanted = append(wanted, own...)
	counterparts, err := span.counterparts(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range counterparts {
		for _, cp := range c.found {
			if m, ok := cp.Methods[span.sym.Name]; ok {
				wanted = append(wanted, m)
			}
		}
	}
	return wanted, nil
}

// sessionCounterparts is what one session's index has on the other side of
// the queried type's interface satisfactions.
type sessionCounterparts struct {
	resolver *xref.Resolver
	found    []xref.Counterpart
}

// counterparts asks every session but the declaring one, which answers from
// its own declarations, for span's symbol's counterparts.
func (span *symbolSpan) counterparts(ctx context.Context) ([]sessionCounterparts, error) {
	if span.declaring == nil {
		return nil, nil
	}
	set, ok, err := span.declaring.resolver().MethodSetOf(ctx, span.sym)
	if err != nil || !ok {
		return nil, err
	}
	var out []sessionCounterparts
	for _, s := range span.related {
		if s == span.declaring {
			continue
		}
		resolver := s.resolver()
		found, err := resolver.Counterparts(ctx, set)
		if err != nil {
			return nil, err
		}
		out = append(out, sessionCounterparts{resolver: resolver, found: found})
	}
	return out, nil
}

// referenceLocations is xref.Resolver.References over every session that has
// the symbol.
func (s *Server) referenceLocations(ctx context.Context, resolver *xref.Resolver, path string, line, col int, includeDecl bool) ([]xref.Location, error) {
	locs, err := resolver.References(ctx, path, line, col, includeDecl)
	if err != nil {
		return nil, err
	}
	span, ok, err := s.spanOf(ctx, resolver, path, line, col)
	if err != nil || !ok {
		return locs, err
	}
	wanted, err := span.wanted(ctx)
	if err != nil {
		return nil, err
	}
	for _, other := range span.related {
		uses, err := other.resolver().Uses(ctx, wanted)
		if err != nil {
			return nil, err
		}
		locs = append(locs, uses...)
	}
	if includeDecl && span.declaring != nil {
		locs = append(locs, span.decl)
	}
	return sortedLocations(locs), nil
}

// implementationLocations is xref.Resolver.Implementation over every session
// that has the symbol.
func (s *Server) implementationLocations(ctx context.Context, resolver *xref.Resolver, path string, line, col int) ([]xref.Location, error) {
	span, ok, err := s.spanOf(ctx, resolver, path, line, col)
	if err != nil {
		return nil, err
	}
	if !ok || span.declaring == nil {
		return resolver.Implementation(ctx, path, line, col)
	}
	// The declaring session answers at the declaration: from anywhere else
	// the symbol's own package is not indexed.
	decl := span.decl
	locs, err := span.declaring.resolver().Implementation(ctx, decl.File, int(decl.Line), int(decl.Col))
	if err != nil {
		return nil, err
	}
	counterparts, err := span.counterparts(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range counterparts {
		for _, cp := range c.found {
			sym := cp.Type
			if span.sym.Kind == index.KindMethod {
				m, ok := cp.Methods[span.sym.Name]
				if !ok {
					continue
				}
				sym = m
			}
			_, loc, found, err := c.resolver.Declaration(ctx, sym)
			if err != nil {
				return nil, err
			}
			if found {
				locs = append(locs, loc)
			}
		}
	}
	return sortedLocations(locs), nil
}

// renameEdits is xref.Resolver.Rename over every session that has the
// symbol. It refuses rather than leave a loaded module's uses behind.
func (s *Server) renameEdits(ctx context.Context, resolver *xref.Resolver, path string, line, col int, newName string) (map[string][]xref.Edit, error) {
	if s.set == nil || s.set.single() {
		return resolver.Rename(ctx, path, line, col, newName)
	}
	if err := s.set.completeForRename(); err != nil {
		return nil, err
	}
	span, ok, err := s.spanOf(ctx, resolver, path, line, col)
	if err != nil {
		return nil, err
	}
	if !ok {
		return resolver.Rename(ctx, path, line, col, newName)
	}
	if span.declaring == nil {
		if ws := s.workspace(); ws != nil && ws.depsInMutableDirs()[span.sym.PkgPath] {
			return nil, refusal("golance: cannot rename: the module declaring " + span.sym.PkgPath + " is not loaded; open one of its files and retry")
		}
		return resolver.Rename(ctx, path, line, col, newName)
	}
	decl := span.decl
	edits, err := span.declaring.resolver().Rename(ctx, decl.File, int(decl.Line), int(decl.Col), newName)
	if err != nil {
		return nil, err
	}

	uses, err := span.renamedUses(ctx)
	if err != nil {
		return nil, err
	}
	addEdits(edits, uses, newName)
	return edits, nil
}

// renamedUses returns the uses a rename of span's symbol rewrites in any
// session: the symbol's and, for a type, those of the fields embedding it
// declares.
func (span *symbolSpan) renamedUses(ctx context.Context) ([]xref.Location, error) {
	targets := []xref.Symbol{span.sym}
	if span.sym.Kind == index.KindType || span.sym.Kind == index.KindInterface {
		for _, s := range span.sessions {
			resolver := s.resolver()
			uses, err := resolver.Uses(ctx, targets[:1])
			if err != nil {
				return nil, err
			}
			fields, err := resolver.EmbeddedFields(ctx, uses)
			if err != nil {
				return nil, err
			}
			targets = append(targets, fields...)
		}
	}
	var uses []xref.Location
	for _, s := range span.sessions {
		found, err := s.resolver().Uses(ctx, targets)
		if err != nil {
			return nil, err
		}
		uses = append(uses, found...)
	}
	return sortedLocations(uses), nil
}

// addEdits adds a rename to newName at each of uses that edits has none for.
func addEdits(edits map[string][]xref.Edit, uses []xref.Location, newName string) {
	type position struct {
		file      string
		line, col uint32
	}
	have := make(map[position]bool)
	for file, fes := range edits {
		for _, e := range fes {
			have[position{file, e.Line, e.Col}] = true
		}
	}
	for _, u := range uses {
		if !have[position{u.File, u.Line, u.Col}] {
			edits[u.File] = append(edits[u.File], xref.Edit{Line: u.Line, Col: u.Col, EndCol: u.EndCol, NewText: newName})
		}
	}
}

// completeForRename reports why some loaded module's uses cannot be told
// right now, nil if every module's can.
func (set *sessionSet) completeForRename() error {
	set.mu.Lock()
	openedRoot, rootKey := set.root, set.rootKey
	set.mu.Unlock()
	for _, s := range set.all() {
		root := s.key.root
		if s == set.primary {
			if rootKey == (sessionKey{}) {
				continue // the opened root is in no module
			}
			root = openedRoot
		}
		switch {
		case s.wsLoadErr.Load() != nil:
			return refusal(fmt.Sprintf("golance: cannot rename: module %s failed to load, so its uses would be missed; fix it or close its files", root))
		case s.resolver() == nil:
			return refusal(fmt.Sprintf("golance: cannot rename yet: module %s has no cross-reference index, retry once it is built", root))
		}
	}
	return nil
}

// refusal is an error answer a client shows its user.
func refusal(message string) error {
	return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), message)
}

// sortedLocations sorts locs and drops duplicates.
func sortedLocations(locs []xref.Location) []xref.Location {
	slices.SortFunc(locs, func(a, b xref.Location) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Col, b.Col), cmp.Compare(a.EndCol, b.EndCol))
	})
	return slices.Compact(locs)
}

// workspaceSymbols returns the symbols matching query of every session whose
// index is ready, ok=false if none is.
func (s *Server) workspaceSymbols(ctx context.Context, query string) (infos []xref.SymbolInfo, ok bool, err error) {
	if s.set == nil || s.set.single() {
		resolver, ok := s.resolverOrWarn(ctx)
		if !ok {
			return nil, false, nil
		}
		infos, err = resolver.WorkspaceSymbol(ctx, query)
		return infos, true, err
	}
	for _, sess := range s.sessions() {
		resolver := sess.resolver()
		if resolver == nil {
			continue
		}
		ok = true
		found, err := resolver.WorkspaceSymbol(ctx, query)
		if err != nil {
			return nil, true, err
		}
		infos = append(infos, found...)
	}
	slices.SortStableFunc(infos, func(a, b xref.SymbolInfo) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Location.File, b.Location.File), cmp.Compare(a.Location.Line, b.Location.Line))
	})
	infos = slices.CompactFunc(infos, func(a, b xref.SymbolInfo) bool { return a.Location == b.Location && a.Name == b.Name })
	return infos[:min(len(infos), workspaceSymbolLimit)], ok, nil
}
