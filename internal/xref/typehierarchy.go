package xref

import (
	"context"
	"errors"
	"fmt"
	"go/types"
	"maps"
	"sort"

	"github.com/sivchari/golance/internal/depindex"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// TypeHierarchyItemInfo describes one candidate in a type hierarchy
// Supertypes/Subtypes result: its own name, defining package, whether it is
// an interface, and its declaration location.
type TypeHierarchyItemInfo struct {
	Name        string
	PkgPath     string
	IsInterface bool
	Location    Location
}

// Supertypes returns every interface that the named type
// or interface at (file, line, col) implements: golance's counterpart of
// gopls's TypeHierarchy Supertypes relation
// (golang.org/x/tools/gopls/internal/golang/type_hierarchy.go's
// relatedTypes, called with methodsets.Supertype). A concrete type's
// supertypes are the interfaces it satisfies -- the identical relation
// Implementation's own concrete -> interfaces direction already computes
// (see interfacesImplementedByTarget) -- while an interface's supertypes are the
// OTHER interfaces whose method set it is a structural superset of:
// typically, but not exclusively (this is a method-set comparison, not a
// literal AST embeds-scan, matching gopls's own methodsets.Index.Search),
// the interfaces it embeds.
func (r *Resolver) Supertypes(ctx context.Context, file string, line, col int) ([]TypeHierarchyItemInfo, error) {
	ctx = r.pinExportCache(ctx)
	target, dep, err := r.typeHierarchyTarget(ctx, file, line, col)
	if err != nil {
		return nil, err
	}
	if dep != nil {
		return r.dependencyHierarchy(ctx, dep, false)
	}

	entries, err := r.ownMethodEntries(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		// A type with no methods trivially implements every zero-method
		// interface (chiefly interface{}/any); no point reporting that,
		// mirroring interfacesImplementedByTarget's identical guard.
		return nil, nil
	}
	key := candidateKey{PkgHash: target.PkgHash, TypeSymbolIDHash: target.IDHash}
	names := methodSymbolEntryNames(entries)
	diag := newImplDiag(names)
	ifaces, err := r.implementedInterfacesByKey(ctx, key, names, diag)
	if err != nil {
		return nil, err
	}

	out, err := r.candidateItems(ctx, ifaces, key, diag)
	if err != nil {
		return nil, err
	}
	found, err := r.dependencyTypesRelatedTo(ctx, target, false)
	if err != nil {
		return nil, err
	}
	out = append(out, found...)
	sortTypeHierarchyItemInfos(out)
	if len(out) == 0 {
		r.logImplDiag("type hierarchy supertypes of "+target.Name, diag)
	}
	return out, nil
}

// candidateItems describes the workspace types among candidates, leaving out
// the queried type self.
func (r *Resolver) candidateItems(ctx context.Context, candidates candidateOccurrences, self candidateKey, diag *implDiag) ([]TypeHierarchyItemInfo, error) {
	var out []TypeHierarchyItemInfo
	for k := range candidates {
		if k == self {
			continue
		}
		name, kind, loc, err := r.symbolByHash(ctx, k.PkgHash, k.TypeSymbolIDHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				diag.skipCandidate(k, err)
				continue
			}
			return nil, err
		}
		pkgPath, ok := r.snap.PathOfHash(k.PkgHash)
		if !ok {
			diag.skipCandidate(k, errUnknownDefiningPackage)
			continue
		}
		out = append(out, TypeHierarchyItemInfo{Name: name, PkgPath: pkgPath, IsInterface: kind == index.KindInterface, Location: loc})
	}
	return out, nil
}

// dependencyTypesRelatedTo returns the dependencies' subtypes, if sub, or
// supertypes of the workspace type target.
func (r *Resolver) dependencyTypesRelatedTo(ctx context.Context, target resolvedSymbol, sub bool) ([]TypeHierarchyItemInfo, error) {
	if r.methodSets == nil {
		return nil, nil
	}
	q, ok, err := r.factsQuery(ctx, target)
	if err != nil || !ok {
		return nil, err
	}
	return r.matchingDependencyTypes(ctx, &q, sub)
}

// matchingDependencyTypes returns the dependencies' types whose method set
// includes q's, if sub, or is included in it.
func (r *Resolver) matchingDependencyTypes(ctx context.Context, q *methodSetQuery, sub bool) ([]TypeHierarchyItemInfo, error) {
	if r.methodSets == nil {
		return nil, nil
	}
	sets, err := r.methodSets.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("xref: index dependency method sets: %w", err)
	}
	var matches []depindex.Match
	if sub {
		matches = sets.Subtypes(q.methods)
	} else {
		matches = sets.Supertypes(q.methods)
	}
	var out []TypeHierarchyItemInfo
	for _, m := range matches {
		loc := Location{File: m.Location.File, Line: m.Location.Line, Col: m.Location.Col, EndCol: m.Location.EndCol}
		if loc.File == "" || loc == q.self {
			continue
		}
		out = append(out, TypeHierarchyItemInfo{Name: m.Name, PkgPath: m.PkgPath, IsInterface: m.Interface, Location: loc})
	}
	return out, nil
}

// dependencyHierarchy is Subtypes, if sub, or Supertypes for a type declared
// outside the workspace.
func (r *Resolver) dependencyHierarchy(ctx context.Context, dep *dependencySymbol, sub bool) ([]TypeHierarchyItemInfo, error) {
	typ, ok := dep.obj.(*types.TypeName)
	if !ok || typ.Pkg() == nil {
		return nil, fmt.Errorf("xref: type hierarchy query not supported for %s", dep.obj.Name())
	}
	named, _ := types.Unalias(typ.Type()).(*types.Named)
	if sub && !types.IsInterface(typ.Type()) {
		return nil, nil
	}
	q, err := r.dependencyQuery(ctx, named, typ)
	if err != nil || len(q.methods) == 0 {
		return nil, err
	}
	q.self, _ = r.declarationOf(typ)
	q.selfPkg = typ.Pkg().Path()
	q.iface = sub // the direction of the workspace's search
	candidates, err := r.workspaceCandidates(ctx, &q)
	if err != nil {
		return nil, err
	}
	diag := newImplDiag(q.names)
	out, err := r.candidateItems(ctx, candidates, candidateKey{}, diag)
	if err != nil {
		return nil, err
	}
	found, err := r.matchingDependencyTypes(ctx, &q, sub)
	if err != nil {
		return nil, err
	}
	out = append(out, found...)
	sortTypeHierarchyItemInfos(out)
	return out, nil
}

// Subtypes returns every type -- concrete or interface --
// that implements the interface at (file, line, col): golance's counterpart
// of gopls's TypeHierarchy Subtypes relation (relatedTypes called with
// methodsets.Subtype). Per gopls's own method-set-based Subtype relation,
// which requires the query type itself to be an interface (see implements'
// "if !types.IsInterface(y) { return false }" in gopls's implementation.go),
// a concrete query type's subtypes are always empty: Go has no notion of
// subclassing a struct. Unlike Implementation's own interface ->
// implementers direction (implementationsOfInterfaceTarget, restricted to
// index.KindType so "Go to Implementations" reports only concrete
// implementers), this deliberately also includes every OTHER interface
// satisfying the query interface (typically by embedding it), matching
// gopls's identical index-wide, kind-unaware Subtype search
// (methodsets.Index.Search scans every package-level type/interface's
// method set alike, with no kind filter of its own).
func (r *Resolver) Subtypes(ctx context.Context, file string, line, col int) ([]TypeHierarchyItemInfo, error) {
	ctx = r.pinExportCache(ctx)
	target, dep, err := r.typeHierarchyTarget(ctx, file, line, col)
	if err != nil {
		return nil, err
	}
	if dep != nil {
		return r.dependencyHierarchy(ctx, dep, true)
	}
	if target.Kind != index.KindInterface {
		return nil, nil // concrete query type: no subtypes, matching gopls
	}

	entries, err := r.ownMethodEntries(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		// interface{}/any: every type in the workspace trivially qualifies,
		// not a useful result -- mirrors implementationsOfInterfaceTarget's
		// identical guard for "Go to Implementations".
		return nil, nil
	}
	return r.subtypesByFacts(ctx, target, entries)
}

// subtypesByFacts is Subtypes' facts-only path, the workspace's types and
// interfaces "Go to Implementations" finds: no export data is decoded.
func (r *Resolver) subtypesByFacts(ctx context.Context, target resolvedSymbol, entries []store.MethodSymbolEntry) ([]TypeHierarchyItemInfo, error) {
	key := candidateKey{PkgHash: target.PkgHash, TypeSymbolIDHash: target.IDHash}
	diag := newImplDiag(methodSymbolEntryNames(entries))
	types, err := r.implementingTypesByKey(ctx, key, entries, diag)
	if err != nil {
		return nil, err
	}
	interfaces, err := r.embeddingInterfacesByKey(ctx, key, entries, diag)
	if err != nil {
		return nil, err
	}
	candidates := maps.Clone(types)
	if candidates == nil {
		candidates = make(candidateOccurrences, len(interfaces))
	}
	maps.Copy(candidates, interfaces)
	out, err := r.candidateItems(ctx, candidates, key, diag)
	if err != nil {
		return nil, err
	}
	found, err := r.dependencyTypesRelatedTo(ctx, target, true)
	if err != nil {
		return nil, err
	}
	out = append(out, found...)
	sortTypeHierarchyItemInfos(out)
	if len(out) == 0 {
		r.logImplDiag("type hierarchy subtypes of "+target.Name, diag)
	}
	return out, nil
}

// interfaceFingerprints returns the fingerprint of each of iface's methods
// by name.
func (r *Resolver) interfaceFingerprints(iface *types.Interface) map[string]uint64 {
	fps := make(map[string]uint64, iface.NumMethods())
	for i := 0; i < iface.NumMethods(); i++ {
		fn := iface.Method(i)
		if sig, ok := fn.Type().(*types.Signature); ok {
			fps[fn.Name()] = r.liveFingerprint(sig)
		}
	}
	return fps
}

// typeHierarchyTarget resolves the type at (file, line, col), returning a
// non-nil dependencySymbol if it is declared outside the workspace. No export
// data is decoded for a workspace type: resolveNamed fails structurally for
// one that is unexported or declared in a _test.go file.
func (r *Resolver) typeHierarchyTarget(ctx context.Context, file string, line, col int) (resolvedSymbol, *dependencySymbol, error) {
	l, c, err := toUint32Pos(line, col)
	if err != nil {
		return resolvedSymbol{}, nil, err
	}
	target, dep, err := r.resolveWithDependency(ctx, file, l, c, false)
	if err != nil {
		return resolvedSymbol{}, nil, err
	}
	if dep == nil && target.Kind != index.KindType && target.Kind != index.KindInterface {
		return resolvedSymbol{}, nil, fmt.Errorf("xref: type hierarchy query not supported for symbol kind %d", target.Kind)
	}
	return target, dep, nil
}

// sortTypeHierarchyItemInfos sorts items by (package, name, file, line) for
// a deterministic Supertypes/Subtypes result order, independent of Go's
// randomized map iteration.
func sortTypeHierarchyItemInfos(items []TypeHierarchyItemInfo) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.PkgPath != b.PkgPath {
			return a.PkgPath < b.PkgPath
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Location.File != b.Location.File {
			return a.Location.File < b.Location.File
		}
		return a.Location.Line < b.Location.Line
	})
}
