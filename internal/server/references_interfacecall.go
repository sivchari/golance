package server

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/xref"
)

// withInterfaceCalls adds to locs, the references found for the symbol at
// (path, line, col), the calls a concrete method's own package makes through
// interfaces the method satisfies. The index relates a method only to the
// interfaces of the workspace, so a call through fmt.Stringer or io.Reader
// is found by type-checking the package, the one place gopls looks for them.
func (s *Server) withInterfaceCalls(ctx context.Context, resolver *xref.Resolver, path string, line, col int, locs protocol.LocationSlice) protocol.LocationSlice {
	cp, calls := s.interfaceCallsAt(ctx, resolver, path, line, col)
	for _, id := range calls {
		if loc, ok := identLocation(cp, id.Pos(), len(id.Name)); ok && !slices.Contains(locs, loc) {
			locs = append(locs, loc)
		}
	}
	slices.SortFunc(locs, compareLocations)
	return locs
}

// withInterfaceCallSites is withInterfaceCalls for locations of the saved
// content, which leave out the calls in a file with unsaved changes.
func (s *Server) withInterfaceCallSites(ctx context.Context, resolver *xref.Resolver, path string, line, col int, locs []xref.Location) []xref.Location {
	cp, calls := s.interfaceCallsAt(ctx, resolver, path, line, col)
	for _, id := range calls {
		p := cp.FileSet().Position(id.Pos())
		if _, _, unsaved := s.dirtyLines(p.Filename); unsaved {
			continue
		}
		locs = append(locs, xref.Location{File: p.Filename, Line: uint32(p.Line), Col: uint32(p.Column), EndCol: uint32(p.Column + len(id.Name))}) //nolint:gosec // bounded by the file
	}
	return sortedLocations(locs)
}

// interfaceCallsAt returns interfaceCalls for the method declared by what is
// at (path, line, col), with the package they are in.
func (s *Server) interfaceCallsAt(ctx context.Context, resolver *xref.Resolver, path string, line, col int) (*check.CheckedPackage, []*ast.Ident) {
	ws := s.waitWorkspace(ctx)
	if ws == nil {
		return nil, nil
	}
	decls, err := resolver.Definition(ctx, path, line, col)
	if err != nil || len(decls) != 1 || !s.declaresMethod(decls[0]) {
		return nil, nil
	}
	cp, err := s.resolveCheckedPackage(ctx, ws, decls[0].File)
	if err != nil {
		s.logger.Printf("server: interface calls of %s: %v", decls[0].File, err)
		return nil, nil
	}
	return cp, interfaceCalls(cp, methodDeclaredAt(cp, decls[0]))
}

// declaresMethod reports whether loc is on a line declaring a method, which
// saves type-checking the package of any other symbol.
func (s *Server) declaresMethod(loc xref.Location) bool {
	text, err := s.overlay.ReadFile(loc.File)
	if err != nil {
		return false
	}
	start, ok := byteOffsetForLineCol(text, loc.Line, 1)
	return ok && strings.HasPrefix(string(text[start:min(start+len("func ("), len(text))]), "func (")
}

// methodDeclaredAt returns the method of a concrete, non-generic type that
// cp declares at loc, nil if there is none.
func methodDeclaredAt(cp *check.CheckedPackage, loc xref.Location) *types.Func {
	for id, obj := range cp.Info().Defs {
		if obj == nil {
			continue
		}
		pos := cp.FileSet().Position(id.Pos())
		if pos.Filename != loc.File || pos.Line != int(loc.Line) || pos.Column != int(loc.Col) {
			continue
		}
		fn, ok := obj.(*types.Func)
		if !ok {
			return nil
		}
		if named := receiverType(fn); named == nil || types.IsInterface(named) || named.TypeParams().Len() > 0 {
			return nil
		}
		return fn
	}
	return nil
}

// receiverType returns the named type fn is a method of, nil if fn is not a
// method of one.
func receiverType(fn *types.Func) *types.Named {
	recv := fn.Signature().Recv()
	if recv == nil {
		return nil
	}
	t := recv.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, _ := types.Unalias(t).(*types.Named)
	return named
}

// interfaceCalls returns the uses in cp of a method of an interface that
// method's receiver satisfies, sharing method's name.
func interfaceCalls(cp *check.CheckedPackage, method *types.Func) []*ast.Ident {
	if method == nil {
		return nil
	}
	receiver := types.NewPointer(receiverType(method))
	var out []*ast.Ident
	for id, obj := range cp.Info().Uses {
		fn, ok := obj.(*types.Func)
		if !ok || fn.Id() != method.Id() {
			continue
		}
		if fn, ok = cp.Declared(fn).(*types.Func); !ok {
			continue
		}
		recv := fn.Signature().Recv()
		if recv == nil {
			continue
		}
		iface, ok := recv.Type().Underlying().(*types.Interface)
		if !ok || !types.Implements(receiver, iface) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// identLocation returns the LSP location of the length bytes at pos.
func identLocation(cp *check.CheckedPackage, pos token.Pos, length int) (protocol.Location, bool) {
	p := cp.FileSet().Position(pos)
	text, ok := cp.FileText(p.Filename)
	if !ok {
		return protocol.Location{}, false
	}
	rng, ok := offsetRangeToLSP(text, p.Offset, p.Offset+length)
	return protocol.Location{URI: uri.File(p.Filename), Range: rng}, ok
}

// compareLocations orders locations by file, then position.
func compareLocations(a, b protocol.Location) int {
	if c := strings.Compare(a.URI.FsPath(), b.URI.FsPath()); c != 0 {
		return c
	}
	if a.Range.Start.Line != b.Range.Start.Line {
		return int(a.Range.Start.Line) - int(b.Range.Start.Line)
	}
	return int(a.Range.Start.Character) - int(b.Range.Start.Character)
}
