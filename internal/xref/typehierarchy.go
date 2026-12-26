package xref

import (
	"context"
	"errors"
	"fmt"
	"go/types"
	"sort"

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

// Supertypes returns every interface in the workspace that the named type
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
	target, err := r.typeHierarchyTarget(ctx, file, line, col)
	if err != nil {
		return nil, err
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

	var out []TypeHierarchyItemInfo
	for k := range ifaces {
		if k == key {
			continue // never report the queried type as its own supertype
		}
		iname, _, loc, err := r.symbolByHash(ctx, k.PkgHash, k.TypeSymbolIDHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				diag.skipCandidate(k, err)
				continue
			}
			return nil, err
		}
		ipath, ok := r.pkgPathByHash[k.PkgHash]
		if !ok {
			diag.skipCandidate(k, errUnknownDefiningPackage)
			continue
		}
		out = append(out, TypeHierarchyItemInfo{Name: iname, PkgPath: ipath, IsInterface: true, Location: loc})
	}
	sortTypeHierarchyItemInfos(out)
	if len(out) == 0 {
		r.logImplDiag("type hierarchy supertypes of "+target.Name, diag)
	}
	return out, nil
}

// Subtypes returns every type in the workspace -- concrete or interface --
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
	target, err := r.typeHierarchyTarget(ctx, file, line, col)
	if err != nil {
		return nil, err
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

// subtypesByFacts is Subtypes' facts-only path: no export data is decoded.
func (r *Resolver) subtypesByFacts(ctx context.Context, target resolvedSymbol, entries []store.MethodSymbolEntry) ([]TypeHierarchyItemInfo, error) {
	key := candidateKey{PkgHash: target.PkgHash, TypeSymbolIDHash: target.IDHash}
	names := methodSymbolEntryNames(entries)
	ifaceFPs := entryFingerprints(entries)
	diag := newImplDiag(names)
	candidates, err := r.candidatesByAllMethodsEitherKind(ctx, names, diag)
	if err != nil {
		return nil, err
	}

	var out []TypeHierarchyItemInfo
	for k, byName := range candidates {
		if k == key {
			continue // never report the queried interface as its own subtype
		}
		info, ok, err := r.confirmSubtypeCandidate(ctx, k, byName, names, ifaceFPs, diag)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, info)
		}
	}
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

// confirmSubtypeCandidate resolves and confirms one Subtypes candidate k by
// its fingerprints (see confirmByFingerprints).
func (r *Resolver) confirmSubtypeCandidate(ctx context.Context, k candidateKey, byName map[string][]store.MethodEntry, names []string, ifaceFPs map[string]uint64, diag *implDiag) (TypeHierarchyItemInfo, bool, error) {
	cname, ckind, loc, err := r.symbolByHash(ctx, k.PkgHash, k.TypeSymbolIDHash)
	if err != nil {
		if errors.Is(err, errSymbolNotFound) {
			diag.skipCandidate(k, err)
			return TypeHierarchyItemInfo{}, false, nil
		}
		return TypeHierarchyItemInfo{}, false, err
	}
	isInterface := ckind == index.KindInterface
	cpath, ok := r.pkgPathByHash[k.PkgHash]
	if !ok {
		diag.skipCandidate(k, errUnknownDefiningPackage)
		return TypeHierarchyItemInfo{}, false, nil
	}
	confirmed, err := r.fingerprintsConfirm(ctx, byName, names, ifaceFPs)
	if err != nil {
		return TypeHierarchyItemInfo{}, false, err
	}
	if !confirmed {
		diag.fingerprintMismatch++
		return TypeHierarchyItemInfo{}, false, nil
	}
	diag.survivors++
	return TypeHierarchyItemInfo{Name: cname, PkgPath: cpath, IsInterface: isInterface, Location: loc}, true, nil
}

// typeHierarchyTarget resolves the type/interface at (file, line, col) --
// shared by Supertypes/Subtypes -- as a resolvedSymbol, without decoding any
// export data: resolveNamed fails structurally for a target that is
// unexported or declared in a _test.go file.
func (r *Resolver) typeHierarchyTarget(ctx context.Context, file string, line, col int) (resolvedSymbol, error) {
	l, c, err := toUint32Pos(line, col)
	if err != nil {
		return resolvedSymbol{}, err
	}
	target, err := r.resolveAt(ctx, file, l, c)
	if err != nil {
		return resolvedSymbol{}, err
	}
	if target.Kind != index.KindType && target.Kind != index.KindInterface {
		return resolvedSymbol{}, fmt.Errorf("xref: type hierarchy query not supported for symbol kind %d", target.Kind)
	}
	return target, nil
}

// candidatesByAllMethodsEitherKind is candidatesByAllMethods' Subtypes
// counterpart: every candidate of EITHER index.KindType or
// index.KindInterface that has ALL of methodNames recorded, unlike
// candidatesByAllMethods (used only for Implementation's "Go to
// Implementations", which reports concrete implementers alone and so is
// always called with a single wantKind). gopls's own global type-hierarchy
// search is kind-unaware in exactly this way -- see Subtypes' own doc.
func (r *Resolver) candidatesByAllMethodsEitherKind(ctx context.Context, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	result := make(candidateOccurrences)
	for i, name := range methodNames {
		set, err := r.methodEntriesOfEitherKind(ctx, name, diag)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			for k, entries := range set {
				result[k] = map[string][]store.MethodEntry{name: entries}
			}
			continue
		}
		for k := range result {
			entries, ok := set[k]
			if !ok {
				delete(result, k)
				continue
			}
			result[k][name] = entries
		}
		if len(result) == 0 {
			return nil, nil
		}
	}
	return result, nil
}

// methodEntriesOfEitherKind is methodEntriesOfKind's kind-unaware
// counterpart: every store.MethodEntry [store.DB.LookupMethod] records for
// methodName whose receiver/interface type is EITHER index.KindType or
// index.KindInterface. See methodEntriesOfKind's own doc for why both the
// candidate type and the method itself are re-checked against the current
// facts index here too.
func (r *Resolver) methodEntriesOfEitherKind(ctx context.Context, methodName string, diag *implDiag) (map[candidateKey][]store.MethodEntry, error) {
	entries, err := r.db.LookupMethod(ctx, methodName)
	if err != nil {
		return nil, err
	}
	diag.recordLookup(methodName, len(entries))
	set := make(map[candidateKey][]store.MethodEntry, len(entries))
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, kind, _, err := r.symbolByHash(ctx, e.PkgHash, e.TypeSymbolIDHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				continue
			}
			return nil, err
		}
		if kind != index.KindType && kind != index.KindInterface {
			continue
		}
		_, mKind, _, err := r.symbolByHash(ctx, e.MethodPkgHash, e.MethodIDHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				continue
			}
			return nil, err
		}
		if mKind != index.KindMethod {
			continue
		}
		k := candidateKey{PkgHash: e.PkgHash, TypeSymbolIDHash: e.TypeSymbolIDHash}
		set[k] = append(set[k], e)
	}
	return set, nil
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
