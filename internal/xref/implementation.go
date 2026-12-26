package xref

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/types/objectpath"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/sigmatch"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// Implementation returns, for an interface at (file, line, col), every
// concrete type in the workspace that implements it; for a concrete named
// type, every interface in the workspace it implements; for a method name
// (either an interface method's declaration or a concrete type's method),
// the corresponding method of every type on the other side of that same
// relationship (see implementationOfMethod). All directions use a sound
// name-based first pass over the method index followed by a
// types.Implements confirmation against export data (see package doc).
//
// With WithDependencies the queried symbol may be a dependency's, and with
// WithMethodSets the result includes the dependencies' types, both as gopls
// does: every package of the import graph is searched.
func (r *Resolver) Implementation(ctx context.Context, file string, line, col int) ([]Location, error) {
	ctx = r.pinExportCache(ctx)
	l, c, err := toUint32Pos(line, col)
	if err != nil {
		return nil, err
	}
	target, dep, err := r.resolveWithDependency(ctx, file, l, c, false)
	if err != nil {
		return nil, err
	}
	if dep != nil {
		return r.dependencyImplementationsOf(ctx, dep)
	}
	locs, err := r.workspaceImplementationsOf(ctx, target)
	if err != nil {
		return nil, err
	}
	return r.addDependencyMatches(ctx, target, locs)
}

// workspaceImplementationsOf is Implementation's result among the workspace's
// own packages, for a symbol one of them declares.
func (r *Resolver) workspaceImplementationsOf(ctx context.Context, target resolvedSymbol) ([]Location, error) {
	pkgPath, ok := r.pkgPathByHash[target.PkgHash]
	if !ok {
		return nil, fmt.Errorf("xref: unknown defining package for hash %d", target.PkgHash)
	}

	switch target.Kind {
	case index.KindMethod:
		return r.implementationOfMethod(ctx, pkgPath, target)
	case index.KindType:
		return r.interfacesImplementedByTarget(ctx, target)
	case index.KindInterface:
		return r.implementationsOfInterfaceTarget(ctx, pkgPath, target)
	default:
		return nil, fmt.Errorf("xref: implementation query not supported for symbol kind %d", target.Kind)
	}
}

// implementationOfMethod handles a Kind == index.KindMethod target. Unlike
// an interface or concrete type name, a method name is never in its
// package's scope, so resolveNamed cannot look it up -- that gap used to
// make an implementation query on a method name fail outright (see
// resolveMethodFunc for the lookup that replaces it). It dispatches on the
// method's receiver: an interface method's implementers are the matching
// methods of every concrete type implementationsOfInterfaceTarget would find
// for its interface; a concrete method's implemented interfaces are the
// matching methods of every interface interfacesImplementedByTarget would
// find for its type.
func (r *Resolver) implementationOfMethod(ctx context.Context, pkgPath string, target resolvedSymbol) ([]Location, error) {
	key, keyOK, err := r.methodReceiverKey(ctx, target)
	if err != nil {
		return nil, err
	}
	if keyOK {
		locs, ok, err := r.implementationOfMethodByKey(ctx, key, target)
		if err != nil {
			return nil, err
		}
		if ok {
			return locs, nil
		}
	}

	// The facts-only lookup missed outright.
	named, err := r.methodReceiver(ctx, pkgPath, target)
	if err != nil {
		return nil, err
	}
	if types.IsInterface(named) {
		return r.methodImplementations(ctx, named, target)
	}
	return r.methodInterfaces(ctx, named, target.Name)
}

// implementationOfMethodByKey attempts implementationOfMethod's facts-only
// path for a receiver already identified by key (see methodReceiverKey):
// ok is false when key's own kind cannot be resolved right now (a facts
// index miss, e.g. target predates the method index), telling the caller
// to fall back to the pre-fix decode-based path instead of treating this as
// a definitive empty result.
func (r *Resolver) implementationOfMethodByKey(ctx context.Context, key candidateKey, target resolvedSymbol) ([]Location, bool, error) {
	recvName, recvKind, _, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
	if err != nil {
		if errors.Is(err, errSymbolNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	recvPkgPath, ok := r.pkgPathByHash[key.PkgHash]
	if !ok {
		return nil, false, nil
	}
	switch recvKind {
	case index.KindInterface:
		locs, err := r.methodImplementationsByKey(ctx, key, recvPkgPath, recvName, target)
		return locs, true, err
	case index.KindType:
		syms, err := r.interfacesSatisfiedByMethodByKey(ctx, key, target.Name)
		if err != nil {
			return nil, true, err
		}
		locs, err := r.locationsOfSymbols(ctx, syms)
		return locs, true, err
	default:
		return nil, false, nil
	}
}

// interfacesImplementedByTarget finds every interface in the workspace that
// the type target implements. target's own method set is read via
// ownMethodEntries, not a decoded *types.Named, whose lookup fails for an
// unexported or _test.go-declared type. Candidate confirmation goes through
// implementedInterfacesByKey/confirmImplementedInterfaceCandidate, which
// tries a decode first and falls back to a facts-only fingerprint comparison
// (receiverSatisfiesMethodEntries) when a candidate interface cannot decode.
func (r *Resolver) interfacesImplementedByTarget(ctx context.Context, target resolvedSymbol) ([]Location, error) {
	entries, err := r.ownMethodEntries(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		// A zero-method type trivially implements every zero-method
		// interface, which is not worth reporting.
		return nil, nil
	}
	key := candidateKey{PkgHash: target.PkgHash, TypeSymbolIDHash: target.IDHash}
	names := methodSymbolEntryNames(entries)
	diag := newImplDiag(names)
	ifaces, err := r.implementedInterfacesByKey(ctx, key, names, diag)
	if err != nil {
		return nil, err
	}
	var out []Location
	for k := range ifaces {
		_, _, loc, err := r.symbolByHash(ctx, k.PkgHash, k.TypeSymbolIDHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				diag.skipCandidate(k, err)
				continue
			}
			return nil, err
		}
		out = append(out, loc)
	}
	sortLocations(out)
	if len(out) == 0 {
		r.logImplDiag("interfaces implemented by "+target.Name, diag)
	}
	return out, nil
}

// implementedInterfacesByKey is implementedInterfacesConfirmByKey's
// memoized entrypoint, sharing r.implementedInterfacesMemo with
// implementedInterfaces (see memoizeByOwnIdentity's doc): key is computed
// the identical way selfCandidateKey derives one from a live *types.Named,
// so the two paths' memo entries for the same real type can never collide
// or diverge.
func (r *Resolver) implementedInterfacesByKey(ctx context.Context, key candidateKey, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	if v, hit := r.implementedInterfacesMemo.get(key); hit {
		return v, nil
	}
	out, err := r.implementedInterfacesConfirmByKey(ctx, key, methodNames, diag)
	if err != nil {
		return nil, err
	}
	r.confirmRuns.Add(1)
	r.implementedInterfacesMemo.put(key, out)
	return out, nil
}

// implementedInterfacesConfirmByKey is implementedInterfacesConfirm's
// facts-only counterpart: key identifies a type/interface whose own export
// data cannot be decoded, so confirmation falls back to
// confirmImplementedInterfaceCandidate's facts-only path
// (receiverSatisfiesInterfaceByFingerprint against a decoded candidate, or
// receiverSatisfiesMethodEntries when the candidate ALSO cannot decode --
// see its own doc) instead of ever calling types.Implements(pointer(named),
// iface), since there is no live *types.Named for key here at all. key's
// own recorded method fingerprints are exactly as sound a confirmation as
// decoding key itself would be. Candidate gathering is otherwise identical
// to implementedInterfacesConfirm.
func (r *Resolver) implementedInterfacesConfirmByKey(ctx context.Context, key candidateKey, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	candidates, err := r.candidatesByAnyMethod(ctx, methodNames, index.KindInterface, diag)
	if err != nil {
		return nil, err
	}
	noReceiver := func() (*types.Named, bool) { return nil, false }

	out := make(candidateOccurrences, len(candidates))
	for ck, byName := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		confirmed, err := r.confirmImplementedInterfaceCandidate(ctx, key, noReceiver, ck, diag)
		if err != nil {
			return nil, err
		}
		if confirmed {
			out[ck] = byName
		}
	}
	diag.survivors += len(out)
	return out, nil
}

// methodSymbolEntryNames returns entries' own method names, for building
// implDiag/candidate-lookup name lists from an ownMethodEntries result.
func methodSymbolEntryNames(entries []store.MethodSymbolEntry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name
	}
	return names
}

// methodImplementationsByKey is methodImplementations' facts-only
// counterpart, for an interface receiver whose own export data cannot be
// decoded (unexported, or declared in a _test.go file): ifaceKey identifies
// the interface directly, bypassing resolveMethodFunc/methodReceiver
// entirely.
func (r *Resolver) methodImplementationsByKey(ctx context.Context, ifaceKey candidateKey, recvPkgPath, recvName string, target resolvedSymbol) ([]Location, error) {
	entries, resolveIface, err := r.interfaceByKey(ctx, ifaceKey, recvPkgPath, recvName)
	if err != nil {
		return nil, err
	}
	diag := newImplDiag(methodSymbolEntryNames(entries))
	impls, err := r.implementingTypesByKey(ctx, ifaceKey, entries, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	embedders, err := r.embeddingInterfacesByKey(ctx, ifaceKey, entries, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	return r.methodLocations(ctx, target, impls, embedders)
}

// methodLocations returns where the candidates' methods named like target are
// declared. A candidate that has target itself by embedding reports its
// declaration only from another package than the declaring one, as gopls
// does.
func (r *Resolver) methodLocations(ctx context.Context, target resolvedSymbol, found ...candidateOccurrences) ([]Location, error) {
	var syms []resolvedSymbol
	for _, candidates := range found {
		for key, byName := range candidates {
			sym, ok := candidateMethodSymbol(byName, target.Name)
			if !ok || sym.PkgHash == target.PkgHash && sym.IDHash == target.IDHash && key.PkgHash == target.PkgHash {
				continue
			}
			syms = append(syms, sym)
		}
	}
	return r.locationsOfSymbols(ctx, syms)
}

// interfaceByKey returns the method entries of the interface ifaceKey and a
// function decoding it, for the candidates the entries cannot confirm.
func (r *Resolver) interfaceByKey(ctx context.Context, ifaceKey candidateKey, pkgPath, name string) ([]store.MethodSymbolEntry, func() (*types.Interface, bool), error) {
	entries, err := r.ownMethodEntries(ctx, ifaceKey.PkgHash, ifaceKey.TypeSymbolIDHash)
	if err != nil {
		return nil, nil, err
	}
	decode := func() (*types.Interface, bool) {
		named, ok := r.resolveNamedOK(ctx, pkgPath, name)
		if !ok {
			return nil, false
		}
		iface, ok := named.Underlying().(*types.Interface)
		return iface, ok
	}
	return entries, decode, nil
}

// methodImplementationSymbolsByKey returns the methodName method of every
// implementer, concrete or interface, as a resolvedSymbol, for References:
// ifaceKey's own method set comes from ownMethodEntries instead of a decoded
// *types.Interface. recvPkgPath/recvName are only used lazily, as the
// last-resort decode fallback (see implementingTypesConfirmByFacts) -- the
// common case never needs them at all.
func (r *Resolver) methodImplementationSymbolsByKey(ctx context.Context, ifaceKey candidateKey, recvPkgPath, recvName, methodName string) ([]resolvedSymbol, error) {
	entries, resolveIface, err := r.interfaceByKey(ctx, ifaceKey, recvPkgPath, recvName)
	if err != nil {
		return nil, err
	}
	diag := newImplDiag(methodSymbolEntryNames(entries))
	impls, err := r.implementingTypesByKey(ctx, ifaceKey, entries, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	embedders, err := r.embeddingInterfacesByKey(ctx, ifaceKey, entries, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	var out []resolvedSymbol
	for _, candidates := range []candidateOccurrences{impls, embedders} {
		for _, byName := range candidates {
			if sym, ok := candidateMethodSymbol(byName, methodName); ok {
				out = append(out, sym)
			}
		}
	}
	if len(out) == 0 {
		r.logImplDiag(fmt.Sprintf("implementations of %s.%s", recvName, methodName), diag)
	}
	return out, nil
}

// implementingTypesByKey is implementingTypesConfirmByFacts' memoized
// entrypoint, sharing r.implementingTypesMemo with implementingTypes (see
// memoizeByOwnIdentity's doc): ifaceKey is computed the identical way
// selfCandidateKey derives one from a live *types.Named, so the two paths'
// memo entries for the same real interface can never collide or diverge.
func (r *Resolver) implementingTypesByKey(ctx context.Context, ifaceKey candidateKey, ifaceMethods []store.MethodSymbolEntry, resolveIface func() (*types.Interface, bool), diag *implDiag) (candidateOccurrences, error) {
	if v, hit := r.implementingTypesMemo.get(ifaceKey); hit {
		return v, nil
	}
	out, err := r.implementingTypesConfirmByFacts(ctx, ifaceMethods, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	r.confirmRuns.Add(1)
	r.implementingTypesMemo.put(ifaceKey, out)
	return out, nil
}

// implementingTypesConfirmByFacts is implementingTypesConfirm's facts-only
// counterpart: ifaceMethods is the queried interface's own full method set
// (names plus canonical fingerprints), read directly from its defining
// package's own facts (see ownMethodEntries) instead of from a decoded
// *types.Interface -- letting this run even when the interface's own export
// data can never be decoded. The fingerprint fast path is otherwise
// identical to implementingTypesConfirm's. resolveIface is called at most
// once, lazily, ONLY for a candidate the fingerprints do not confirm: the
// same last-resort types.Implements fallback implementingTypesConfirm's own
// per-candidate decode branch uses. A candidate that reaches the fallback
// while resolveIface reports false (interface genuinely undecodable) is left
// unconfirmed rather than guessed at either way.
func (r *Resolver) implementingTypesConfirmByFacts(ctx context.Context, ifaceMethods []store.MethodSymbolEntry, resolveIface func() (*types.Interface, bool), diag *implDiag) (candidateOccurrences, error) {
	methodNames := methodSymbolEntryNames(ifaceMethods)
	ifaceFPs := make(map[string]uint64, len(ifaceMethods))
	for _, m := range ifaceMethods {
		if m.Entry.Fingerprint != 0 {
			ifaceFPs[m.Name] = m.Entry.Fingerprint
		}
	}

	candidates, err := r.candidatesByAllMethods(ctx, methodNames, index.KindType, diag)
	if err != nil {
		return nil, err
	}

	var iface *types.Interface
	var ifaceResolved bool
	out := make(candidateOccurrences, len(candidates))
	for key, byName := range candidates {
		confirmed, err := r.fingerprintsConfirm(ctx, byName, methodNames, ifaceFPs)
		if err != nil {
			return nil, err
		}
		if confirmed {
			out[key] = byName
			diag.survivors++
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ifaceResolved {
			iface, _ = resolveIface()
			ifaceResolved = true
		}
		if iface == nil {
			diag.fingerprintMismatch++
			continue
		}
		cname, _, _, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
		if err != nil {
			if !errors.Is(err, errSymbolNotFound) {
				return nil, err
			}
			diag.skipCandidate(key, err)
			continue
		}
		cpath, ok := r.pkgPathByHash[key.PkgHash]
		if !ok {
			diag.skipCandidate(key, errUnknownDefiningPackage)
			continue
		}
		cnamed, err := r.resolveNamed(ctx, cpath, cname)
		if err != nil {
			diag.skip(cpath, cname, err)
			continue
		}
		if !types.Implements(types.NewPointer(cnamed), iface) {
			diag.fingerprintMismatch++
			continue
		}
		out[key] = byName
		diag.survivors++
	}
	return out, nil
}

// embeddingInterfacesByKey is embeddingInterfacesConfirmByFacts' memoized
// entrypoint, sharing r.embeddingInterfacesMemo with embeddingInterfaces
// (see memoizeByOwnIdentity's doc): ifaceKey is computed the identical way
// selfCandidateKey derives one from a live *types.Named, so the two paths'
// memo entries for the same real interface can never collide or diverge.
func (r *Resolver) embeddingInterfacesByKey(ctx context.Context, ifaceKey candidateKey, ifaceMethods []store.MethodSymbolEntry, resolveIface func() (*types.Interface, bool), diag *implDiag) (candidateOccurrences, error) {
	if v, hit := r.embeddingInterfacesMemo.get(ifaceKey); hit {
		return v, nil
	}
	out, err := r.embeddingInterfacesConfirmByFacts(ctx, ifaceKey, ifaceMethods, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	r.confirmRuns.Add(1)
	r.embeddingInterfacesMemo.put(ifaceKey, out)
	return out, nil
}

// embeddingInterfacesConfirmByFacts is embeddingInterfacesConfirm's
// facts-only counterpart, mirroring implementingTypesConfirmByFacts's own
// relationship to implementingTypesConfirm: ifaceMethods is the queried
// interface's own full method set read from facts (see ownMethodEntries)
// instead of a decoded *types.Interface, candidates are gathered from
// index.KindInterface instead of index.KindType, ifaceKey itself is
// excluded from its own candidates (mirroring embeddingInterfacesConfirm's
// identical selfKey exclusion -- ifaceKey trivially has all of its own
// methods), and the decode fallback (confirmEmbeddingCandidate) compares an
// interface candidate directly rather than through a *types.Pointer.
func (r *Resolver) embeddingInterfacesConfirmByFacts(ctx context.Context, ifaceKey candidateKey, ifaceMethods []store.MethodSymbolEntry, resolveIface func() (*types.Interface, bool), diag *implDiag) (candidateOccurrences, error) {
	methodNames := methodSymbolEntryNames(ifaceMethods)
	ifaceFPs := make(map[string]uint64, len(ifaceMethods))
	for _, m := range ifaceMethods {
		if m.Entry.Fingerprint != 0 {
			ifaceFPs[m.Name] = m.Entry.Fingerprint
		}
	}

	candidates, err := r.candidatesByAllMethods(ctx, methodNames, index.KindInterface, diag)
	if err != nil {
		return nil, err
	}

	var iface *types.Interface
	var ifaceResolved bool
	out := make(candidateOccurrences, len(candidates))
	for key, byName := range candidates {
		if key == ifaceKey {
			continue
		}
		confirmed, err := r.fingerprintsConfirm(ctx, byName, methodNames, ifaceFPs)
		if err != nil {
			return nil, err
		}
		if confirmed {
			out[key] = byName
			diag.survivors++
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ifaceResolved {
			iface, _ = resolveIface()
			ifaceResolved = true
		}
		if iface == nil {
			diag.fingerprintMismatch++
			continue
		}
		confirmed, err = r.confirmEmbeddingCandidate(ctx, key, iface, diag)
		if err != nil {
			return nil, err
		}
		if confirmed {
			out[key] = byName
			diag.survivors++
		}
	}
	return out, nil
}

// methodReceiver resolves target's own *types.Func (via resolveMethodFunc)
// and returns its receiver's named type, shared by implementationOfMethod's
// dispatch above and correspondingMethodSymbols' below -- both need to
// classify target's receiver as an interface or a concrete type before
// picking a direction to search in.
func (r *Resolver) methodReceiver(ctx context.Context, pkgPath string, target resolvedSymbol) (*types.Named, error) {
	fn, err := r.resolveMethodFunc(ctx, pkgPath, target.IDHash)
	if err != nil {
		return nil, err
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil, fmt.Errorf("xref: %s has no receiver", target.Name)
	}
	recvType := sig.Recv().Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	named, ok := recvType.(*types.Named)
	if !ok {
		return nil, fmt.Errorf("xref: receiver of %s is not a named type", target.Name)
	}
	return named, nil
}

// correspondingMethodSymbols is implementationOfMethod's resolvedSymbol
// counterpart, for References (see xref.go): given a method target, it
// returns the matching method of every type on the other side of the same
// interface/implementer relationship implementationOfMethod would list
// Locations for, as resolvedSymbols a caller can feed back into
// locationsFor. Both directions are wired in: an interface method's
// implementers (methodImplementationSymbolsByKey) and, symmetrically, a
// concrete method's satisfied interfaces (interfacesSatisfiedByMethodByKey) -- see the
// latter's doc for why that direction no longer carries the cost that used
// to keep it out of References.
func (r *Resolver) correspondingMethodSymbols(ctx context.Context, target resolvedSymbol) ([]resolvedSymbol, error) {
	key, ok, err := r.methodReceiverKey(ctx, target)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	recvName, recvKind, _, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
	if err != nil {
		if errors.Is(err, errSymbolNotFound) {
			return nil, nil
		}
		return nil, err
	}
	recvPkgPath, ok := r.pkgPathByHash[key.PkgHash]
	if !ok {
		return nil, nil
	}

	// The interfaces requiring no more than the receiver has count for an
	// interface's method too, as gopls matches in both directions.
	satisfied, err := r.interfacesSatisfiedByMethodByKey(ctx, key, target.Name)
	if err != nil || recvKind != index.KindInterface {
		return satisfied, err
	}
	implementers, err := r.methodImplementationSymbolsByKey(ctx, key, recvPkgPath, recvName, target.Name)
	if err != nil {
		return nil, err
	}
	return slices.Concat(implementers, satisfied), nil
}

// methodReceiverKey resolves target's receiver type identity directly from
// the facts index -- the reverse of candidateMethodSymbol: among
// target.Name's own bucketMethod postings (store.DB.LookupMethod), it finds
// the entries recorded for target's own (MethodPkgHash, MethodIDHash) and
// returns the candidateKey of the type declaring the method. Types that have
// the method by embedding are recorded under the same method and are not its
// receiver. This needs no export data at all, unlike
// resolveMethodFunc's objectpath-over-export lookup, which fails
// structurally for a method whose receiver type is unexported (export data
// never carries an unexported package-scope type) or declared in a
// _test.go file (Export is always built from non-test files alone -- see
// internal/index's checkOnePackage). ok is false when no entry matches,
// e.g. target predates the method index or was since removed.
func (r *Resolver) methodReceiverKey(ctx context.Context, target resolvedSymbol) (key candidateKey, ok bool, err error) {
	entries, err := r.db.LookupMethod(ctx, target.Name)
	if err != nil {
		return candidateKey{}, false, err
	}
	entries = slices.DeleteFunc(entries, func(e store.MethodEntry) bool {
		return e.MethodPkgHash != target.PkgHash || e.MethodIDHash != target.IDHash
	})
	if len(entries) == 0 {
		return candidateKey{}, false, nil
	}
	receiver, err := r.declaringEntry(ctx, target, entries)
	if err != nil {
		return candidateKey{}, false, err
	}
	return candidateKey{PkgHash: receiver.PkgHash, TypeSymbolIDHash: receiver.TypeSymbolIDHash}, true, nil
}

// declaringEntry returns the entry of entries, all recorded for the method
// target, whose type declares it: the others have it by embedding. The first
// of them answers if no named type declares it (an embedded literal
// interface's method, say).
func (r *Resolver) declaringEntry(ctx context.Context, target resolvedSymbol, entries []store.MethodEntry) (store.MethodEntry, error) {
	if len(entries) == 1 {
		return entries[0], nil
	}
	_, _, loc, err := r.symbolByHash(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		return entries[0], ignoreNotFound(err)
	}
	declaring := declaringTypeName(loc)
	for _, e := range entries {
		if e.PkgHash != target.PkgHash {
			continue
		}
		name, _, _, err := r.symbolByHash(ctx, e.PkgHash, e.TypeSymbolIDHash)
		if err != nil {
			if err := ignoreNotFound(err); err != nil {
				return store.MethodEntry{}, err
			}
			continue
		}
		if name == declaring {
			return e, nil
		}
	}
	return entries[0], nil
}

// declaringTypeName returns the name of the type declaration that declares
// the method named at loc: a method declaration's receiver base type, or the
// interface type listing it. It is empty if the file cannot be parsed there.
func declaringTypeName(loc Location) string {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, loc.File, nil, parser.SkipObjectResolution)
	if file == nil {
		return ""
	}
	at := func(name *ast.Ident) bool {
		p := fset.Position(name.Pos())
		return u32pos(p.Line) == loc.Line && u32pos(p.Column) == loc.Col
	}
	var found string
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) > 0 && at(d.Name) {
				return baseTypeName(d.Recv.List[0].Type)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				typ, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				iface, ok := typ.Type.(*ast.InterfaceType)
				if !ok {
					continue
				}
				for _, field := range iface.Methods.List {
					if slices.ContainsFunc(field.Names, at) {
						found = typ.Name.Name
					}
				}
			}
		}
	}
	return found
}

// baseTypeName returns the type name of the receiver type expression expr.
func baseTypeName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

// interfacesSatisfiedByMethodByKey is correspondingMethodSymbols' concrete
// -> interfaces direction: given the methodName method of key, a concrete
// receiver, it returns the matching method of every workspace interface the
// receiver satisfies -- what a call through an interface-typed variable
// resolves to, and so what References on the concrete method must union in.
// The receiver's own export data is never decoded.
func (r *Resolver) interfacesSatisfiedByMethodByKey(ctx context.Context, key candidateKey, methodName string) ([]resolvedSymbol, error) {
	mkey := methodMemoKey{Type: key, Method: methodName}
	if v, hit := r.interfacesSatisfiedByMethodMemo.get(mkey); hit {
		return v, nil
	}
	out, err := r.interfacesSatisfiedByMethodByKeyConfirm(ctx, key, methodName)
	if err != nil {
		return nil, err
	}
	r.confirmRuns.Add(1)
	r.interfacesSatisfiedByMethodMemo.put(mkey, out)
	return out, nil
}

// interfacesSatisfiedByMethodByKeyConfirm gathers candidate interfaces from a
// SINGLE [store.DB.LookupMethod] posting list (methodName alone), unlike
// implementedInterfaces, which unions candidates across every name of a
// type's method set: that union is too expensive for References' hot path.
// An empty result is the overwhelmingly common case, so it is not logged
// through implDiag.
func (r *Resolver) interfacesSatisfiedByMethodByKeyConfirm(ctx context.Context, key candidateKey, methodName string) ([]resolvedSymbol, error) {
	diag := newImplDiag([]string{methodName})
	candidates, err := r.methodEntriesOfKind(ctx, methodName, index.KindInterface, diag)
	if err != nil {
		return nil, err
	}

	var out []resolvedSymbol
	for ikey, methodEntries := range candidates {
		if ikey == key {
			continue // an interface's method does not correspond to itself
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		satisfied, err := r.receiverSatisfiesCandidateInterface(ctx, key, ikey)
		if err != nil {
			return nil, err
		}
		if !satisfied {
			continue
		}
		if sym, ok := candidateMethodSymbol(map[string][]store.MethodEntry{methodName: methodEntries}, methodName); ok {
			out = append(out, sym)
		}
	}
	return out, nil
}

// receiverSatisfiesCandidateInterface reports whether key's receiver
// satisfies the interface candidate ikey: it decodes ikey when possible
// (interfaces are conventionally exported) and confirms via
// receiverSatisfiesInterfaceByFingerprint, falling back to
// receiverSatisfiesMethodEntries against ikey's own full facts method set
// (ownMethodEntries) when ikey's own export data cannot be decoded
// (unexported, or declared in a _test.go file -- the F6 gap this closes).
func (r *Resolver) receiverSatisfiesCandidateInterface(ctx context.Context, key, ikey candidateKey) (bool, error) {
	iname, _, _, err := r.symbolByHash(ctx, ikey.PkgHash, ikey.TypeSymbolIDHash)
	if err != nil {
		if errors.Is(err, errSymbolNotFound) {
			return false, nil
		}
		return false, err
	}
	ipath, ok := r.pkgPathByHash[ikey.PkgHash]
	if !ok {
		return false, nil
	}
	inamed, err := r.resolveNamed(ctx, ipath, iname)
	if err != nil {
		entries, oerr := r.ownMethodEntries(ctx, ikey.PkgHash, ikey.TypeSymbolIDHash)
		if oerr != nil {
			return false, oerr
		}
		return r.receiverSatisfiesMethodEntries(ctx, key, entries)
	}
	iface, ok := inamed.Underlying().(*types.Interface)
	if !ok {
		return false, nil
	}
	return r.receiverSatisfiesInterfaceByFingerprint(ctx, key, iface)
}

// receiverHasFingerprint reports whether key's receiver has a method named
// name with canonical signature fingerprint want recorded under
// bucketMethod -- the single per-method comparison
// receiverSatisfiesInterfaceByFingerprint and receiverSatisfiesMethodEntries
// both build on, whether the interface side they check against comes from a
// live decoded *types.Interface or from facts-only method entries.
func (r *Resolver) receiverHasFingerprint(ctx context.Context, key candidateKey, name string, want uint64) (bool, error) {
	entries, err := r.db.LookupMethod(ctx, name)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.PkgHash != key.PkgHash || e.TypeSymbolIDHash != key.TypeSymbolIDHash || e.Fingerprint == 0 {
			continue
		}
		same, err := r.sameSignature(ctx, want, e.Fingerprint)
		if err != nil || same {
			return same, err
		}
	}
	return false, nil
}

// receiverSatisfiesInterfaceByFingerprint reports whether key's receiver
// has every one of iface's declared methods, by name and canonical
// signature fingerprint (index.MethodFingerprint), recorded under
// bucketMethod -- the same comparison implementingTypesConfirm makes for a
// candidate implementer, applied here to a single, already-known
// candidateKey instead of a name-based shortlist.
func (r *Resolver) receiverSatisfiesInterfaceByFingerprint(ctx context.Context, key candidateKey, iface *types.Interface) (bool, error) {
	for i := 0; i < iface.NumMethods(); i++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		fn := iface.Method(i)
		sig, ok := fn.Type().(*types.Signature)
		if !ok {
			return false, nil
		}
		matched, err := r.receiverHasFingerprint(ctx, key, fn.Name(), r.liveFingerprint(sig))
		if err != nil {
			return false, err
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

// receiverSatisfiesMethodEntries is receiverSatisfiesInterfaceByFingerprint's
// facts-only counterpart: entries is a CANDIDATE interface's own full
// method set (see ownMethodEntries), used when that candidate's own export
// data cannot be decoded (unexported, or declared in a _test.go file) --
// implementedInterfacesConfirm/implementedInterfacesConfirmByKey's
// candidate-side fix, mirroring implementingTypesConfirm's fingerprint fast
// path in the opposite direction. A method whose signature is unknown
// (Fingerprint == 0) can never be confirmed this way -- since the candidate
// itself is what cannot decode here, there is no types.Implements fallback
// available either, so this reports false rather than a false positive.
func (r *Resolver) receiverSatisfiesMethodEntries(ctx context.Context, key candidateKey, entries []store.MethodSymbolEntry) (bool, error) {
	for _, m := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if m.Entry.Fingerprint == 0 {
			return false, nil
		}
		matched, err := r.receiverHasFingerprint(ctx, key, m.Name, m.Entry.Fingerprint)
		if err != nil {
			return false, err
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

// confirmImplementedInterfaceCandidate confirms whether the receiver
// identified by recvKey implements the candidate interface identified by
// candKey, for implementedInterfacesConfirm/implementedInterfacesConfirmByKey.
// It decodes the candidate when possible (interfaces are conventionally
// exported, so this is the common case) and confirms via types.Implements,
// using resolveReceiver to lazily obtain the receiver's own live
// *types.Named for that comparison -- ok is false when the caller has none
// to give (implementedInterfacesConfirmByKey's own facts-only receiver), in
// which case this falls back to receiverSatisfiesInterfaceByFingerprint
// instead. When the CANDIDATE's own export data cannot be decoded
// (unexported, or declared in a _test.go file -- the F6/F7 gap this closes),
// this falls back to receiverSatisfiesMethodEntries: a pure facts
// fingerprint comparison against the candidate's own ownMethodEntries,
// needing no decode of either side. Soundness mirrors
// implementingTypesConfirm's fingerprint fast path, applied here in the
// opposite direction. Where either method set mentions type parameters,
// genericSatisfies decides instead.
func (r *Resolver) confirmImplementedInterfaceCandidate(ctx context.Context, recvKey candidateKey, resolveReceiver func() (*types.Named, bool), candKey candidateKey, diag *implDiag) (bool, error) {
	iname, _, _, err := r.symbolByHash(ctx, candKey.PkgHash, candKey.TypeSymbolIDHash)
	if err != nil {
		if !errors.Is(err, errSymbolNotFound) {
			return false, err
		}
		diag.skipCandidate(candKey, err)
		return false, nil
	}
	ipath, ok := r.pkgPathByHash[candKey.PkgHash]
	if !ok {
		diag.skipCandidate(candKey, errUnknownDefiningPackage)
		return false, nil
	}
	entries, err := r.ownMethodEntries(ctx, candKey.PkgHash, candKey.TypeSymbolIDHash)
	if err != nil {
		return false, err
	}
	if satisfies, decided, err := r.genericSatisfies(ctx, recvKey, entries); err != nil || decided {
		return satisfies, err
	}
	inamed, err := r.resolveNamed(ctx, ipath, iname)
	if err != nil {
		return r.receiverSatisfiesMethodEntries(ctx, recvKey, entries)
	}
	iface, ok := inamed.Underlying().(*types.Interface)
	if !ok {
		return false, nil
	}
	named, ok := resolveReceiver()
	if !ok {
		return r.receiverSatisfiesInterfaceByFingerprint(ctx, recvKey, iface)
	}
	return types.Implements(types.NewPointer(named), iface), nil
}

// methodMemoKey identifies one interfacesSatisfiedByMethodByKey memo entry
// (see Resolver.interfacesSatisfiedByMethodMemo): the receiver's candidateKey
// plus the single method name that direction is bounded to (see
// interfacesSatisfiedByMethodByKeyConfirm's own doc), since -- unlike
// implementingTypes/embeddingInterfaces/implementedInterfaces, whose
// methodNames argument is always deterministically named's/ifaceNamed's own
// FULL method set -- this direction's result genuinely varies by which
// single method name a query asked about.
type methodMemoKey struct {
	Type   candidateKey
	Method string
}

// resolveMethodFunc decodes pkgPath's export data and looks up the
// *types.Func for the method whose facts-recorded SymbolID hash is idHash,
// via the objectpath it was originally indexed under (see index's
// symbolID) -- the inverse of what facts extraction computed. objectpath
// encodes a method by its structural position within its declaring type
// (not its source position), so this resolves to the same object
// regardless of which independently-decoded copy of pkgPath it comes from.
func (r *Resolver) resolveMethodFunc(ctx context.Context, pkgPath string, idHash uint64) (*types.Func, error) {
	strs, err := r.db.SymbolIDStrings(ctx, idHash)
	if err != nil {
		return nil, err
	}
	var objPath string
	for _, s := range strs {
		p, op, ok := splitSymbolID(s)
		if ok && p == pkgPath {
			objPath = op
			break
		}
	}
	if objPath == "" {
		return nil, fmt.Errorf("xref: no recorded SymbolID for method in package %s", pkgPath)
	}

	u, err := r.unitBlob(ctx, store.Hash(pkgPath))
	if err != nil {
		return nil, fmt.Errorf("xref: read export data for %s: %w", pkgPath, err)
	}
	fset, cache := r.exportCacheFor(ctx)
	tpkg, err := typecheck.ReadExport(u.Export, fset, pkgPath, cache)
	if err != nil {
		r.logDecodeFailureOnce(pkgPath, err)
		return nil, fmt.Errorf("xref: decode export data for %s: %w", pkgPath, err)
	}
	obj, err := objectpath.Object(tpkg, objectpath.Path(objPath))
	if err != nil {
		return nil, fmt.Errorf("xref: resolve %s#%s: %w", pkgPath, objPath, err)
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil, fmt.Errorf("xref: %s#%s is not a method", pkgPath, objPath)
	}
	return fn, nil
}

// implementationsOfInterfaceTarget finds every concrete type in the
// workspace that implements the interface target, plus every OTHER interface
// whose own method set is a superset of its -- typically because it embeds
// it, directly or transitively -- as gopls treats embedding as an
// implementation relationship too.
//
// The empty interface is deliberately excluded: every type trivially
// implements it, so "every type" is not a useful result.
//
// Both directions are resolved from facts (implementingTypesByKey/
// embeddingInterfacesByKey), with resolveIface as their shared, lazy,
// at-most-once decode fallback for a candidate whose facts do not confirm it.
func (r *Resolver) implementationsOfInterfaceTarget(ctx context.Context, pkgPath string, target resolvedSymbol) ([]Location, error) {
	entries, err := r.ownMethodEntries(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	key := candidateKey{PkgHash: target.PkgHash, TypeSymbolIDHash: target.IDHash}
	resolveIface := func() (*types.Interface, bool) {
		named, ok := r.resolveNamedOK(ctx, pkgPath, target.Name)
		if !ok {
			return nil, false
		}
		iface, ok := named.Underlying().(*types.Interface)
		return iface, ok
	}
	diag := newImplDiag(methodSymbolEntryNames(entries))
	impls, err := r.implementingTypesByKey(ctx, key, entries, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	embedders, err := r.embeddingInterfacesByKey(ctx, key, entries, resolveIface, diag)
	if err != nil {
		return nil, err
	}
	var out []Location
	out, err = r.appendCandidateLocations(ctx, out, impls, diag)
	if err != nil {
		return nil, err
	}
	out, err = r.appendCandidateLocations(ctx, out, embedders, diag)
	if err != nil {
		return nil, err
	}
	sortLocations(out)
	if len(out) == 0 {
		r.logImplDiag("implementations of interface "+target.Name, diag)
	}
	return out, nil
}

// appendCandidateLocations resolves each candidate in impls to its
// declaration Location via symbolByHash and appends it to out, recording an
// unresolvable candidate in diag rather than failing the whole query.
func (r *Resolver) appendCandidateLocations(ctx context.Context, out []Location, impls candidateOccurrences, diag *implDiag) ([]Location, error) {
	for key := range impls {
		_, _, loc, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				diag.skipCandidate(key, err)
				continue
			}
			return nil, err
		}
		out = append(out, loc)
	}
	return out, nil
}

// memoizeByOwnIdentity runs confirm -- one call to implementingTypesConfirm/
// embeddingInterfacesConfirm/implementedInterfacesConfirm -- through memo,
// keyed by named's own candidateKey (via selfCandidateKey). All three share
// this shape because each one's own methodNames argument is always
// deterministically named's/ifaceNamed's own FULL method set (every one of
// their callers builds it that way -- see implementationsOfInterfaceTarget,
// interfacesImplementedByTarget and methodInterfaceSymbols), so named's identity
// alone is a sufficient memo key without also needing methodNames itself in
// it (unlike interfacesSatisfiedByMethodByKey's methodMemoKey, whose
// direction is
// deliberately bounded to a single, caller-chosen method name -- see its
// doc). named with no package (selfCandidateKey's ok=false; never a real
// workspace interface/type) always misses and falls straight through to
// confirm, unmemoized.
func memoizeByOwnIdentity[V any](r *Resolver, named *types.Named, memo *confirmMemo[candidateKey, V], confirm func() (V, error)) (V, error) {
	key, ok := selfCandidateKey(named)
	if ok {
		if v, hit := memo.get(key); hit {
			return v, nil
		}
	}
	out, err := confirm()
	if err != nil {
		var zero V
		return zero, err
	}
	r.confirmRuns.Add(1)
	if ok {
		memo.put(key, out)
	}
	return out, nil
}

// embeddingInterfaces is embeddingInterfacesConfirm's memoized entrypoint;
// see memoizeByOwnIdentity's doc.
func (r *Resolver) embeddingInterfaces(ctx context.Context, ifaceNamed *types.Named, iface *types.Interface, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	return memoizeByOwnIdentity(r, ifaceNamed, r.embeddingInterfacesMemo, func() (candidateOccurrences, error) {
		return r.embeddingInterfacesConfirm(ctx, ifaceNamed, iface, methodNames, diag)
	})
}

// embeddingInterfacesConfirm finds every interface in the workspace, OTHER
// than ifaceNamed itself, whose own (already-flattened, promotion-included)
// method set is a superset of ifaceNamed's methodNames -- i.e. every
// interface that embeds ifaceNamed, directly or through further embedding.
// Candidate gathering and fingerprint confirmation mirror
// implementingTypesConfirm exactly (see its doc), with two differences
// specific to an interface candidate: confirmation calls
// types.Implements(cnamed, iface) directly, with no *types.Pointer wrapping
// (an interface's method set already is its value method set, unlike a
// concrete receiver), and ifaceNamed's own candidateKey is excluded before
// either the fingerprint or decode path runs -- ifaceNamed trivially has
// all of its own methods (both by fingerprint and by types.Implements), so
// without this exclusion it would always list itself as its own
// "implementer".
func (r *Resolver) embeddingInterfacesConfirm(ctx context.Context, ifaceNamed *types.Named, iface *types.Interface, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	ifaceFPs := r.interfaceFingerprints(iface)
	selfKey, haveSelfKey := selfCandidateKey(ifaceNamed)

	candidates, err := r.candidatesByAllMethods(ctx, methodNames, index.KindInterface, diag)
	if err != nil {
		return nil, err
	}

	out := make(candidateOccurrences, len(candidates))
	for key, byName := range candidates {
		if haveSelfKey && key == selfKey {
			continue
		}
		confirmed, err := r.fingerprintsConfirm(ctx, byName, methodNames, ifaceFPs)
		if err != nil {
			return nil, err
		}
		if !confirmed {
			confirmed, err = r.confirmEmbeddingCandidate(ctx, key, iface, diag)
			if err != nil {
				return nil, err
			}
		}
		if confirmed {
			out[key] = byName
			diag.survivors++
		}
	}
	return out, nil
}

// confirmEmbeddingCandidate decodes key's own export data and confirms it
// via types.Implements, for a candidate embeddingInterfaces' fingerprint
// fast path did not already confirm -- the same decode-fallback
// implementingTypes' own loop inlines (see its doc), split out here as its
// own function to keep embeddingInterfaces' own loop within this package's
// complexity budget.
func (r *Resolver) confirmEmbeddingCandidate(ctx context.Context, key candidateKey, iface *types.Interface, diag *implDiag) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cname, _, _, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
	if err != nil {
		if !errors.Is(err, errSymbolNotFound) {
			return false, err
		}
		diag.skipCandidate(key, err)
		return false, nil
	}
	cpath, ok := r.pkgPathByHash[key.PkgHash]
	if !ok {
		diag.skipCandidate(key, errUnknownDefiningPackage)
		return false, nil
	}
	cnamed, err := r.resolveNamed(ctx, cpath, cname)
	if err != nil {
		diag.skip(cpath, cname, err)
		return false, nil
	}
	if !types.Implements(cnamed, iface) {
		diag.fingerprintMismatch++
		return false, nil
	}
	return true, nil
}

// selfCandidateKey computes named's own candidateKey, the same way facts
// extraction's symbolID (internal/index/facts.go) computed it for named's
// defining identifier: named's package path plus its objectpath-encoded
// position within it. embeddingInterfaces
// uses this to exclude named's own type from its embedding-interface
// candidates. ok is false when named has no package (the predeclared
// scope), which never happens for a workspace interface reaching this call.
func selfCandidateKey(named *types.Named) (key candidateKey, ok bool) {
	pkg := named.Obj().Pkg()
	if pkg == nil {
		return candidateKey{}, false
	}
	enc := new(typecheck.PathEncoder)
	objPath, err := enc.For(named.Obj())
	if err != nil {
		return candidateKey{}, false
	}
	pkgPath := pkg.Path()
	return candidateKey{
		PkgHash:          store.Hash(pkgPath),
		TypeSymbolIDHash: store.Hash(store.BuildSymbolID(pkgPath, string(objPath))),
	}, true
}

// methodImplementations is implementationsOfInterfaceTarget's method-granular
// counterpart, for an implementation query on iface's methodName method
// itself rather than on iface's name: it returns each implementer's
// matching method location instead of the implementer type's own
// declaration location.
func (r *Resolver) methodImplementations(ctx context.Context, named *types.Named, target resolvedSymbol) ([]Location, error) {
	iface, ok := named.Underlying().(*types.Interface)
	if !ok {
		return nil, fmt.Errorf("xref: %s is not an interface", named.Obj().Name())
	}
	names := make([]string, iface.NumMethods())
	for i := range names {
		names[i] = iface.Method(i).Name()
	}
	diag := newImplDiag(names)
	impls, err := r.implementingTypes(ctx, named, iface, names, diag)
	if err != nil {
		return nil, err
	}
	embedders, err := r.embeddingInterfaces(ctx, named, iface, names, diag)
	if err != nil {
		return nil, err
	}
	return r.methodLocations(ctx, target, impls, embedders)
}

// candidateKey identifies one indexed type (interface or concrete)
// independent of which method name a query happened to find it under: the
// same (PkgHash, TypeSymbolIDHash) pair recurs across every method-name
// bucket a multi-method type is indexed under, but a store.MethodEntry's
// OTHER fields (MethodIDHash, Fingerprint, ...) are specific to one single
// method -- grouping by candidateKey alone, instead of by whole
// store.MethodEntry values, is what makes intersecting/unioning
// [store.DB.LookupMethod] results across several method names correct (see
// candidatesByAllMethods/candidatesByAnyMethod).
type candidateKey struct {
	PkgHash          uint64
	TypeSymbolIDHash uint64
}

// candidateOccurrences maps a candidate type to the store.MethodEntry
// records recorded for it, per required method name (one query's worth).
// There is usually exactly one occurrence per name; more than one means a
// type's method signature changed since an earlier index write and the old
// entry was never removed (see applyIndexEntries's doc) -- confirmation
// treats any matching occurrence as sufficient, never requiring all of them
// to agree.
type candidateOccurrences map[candidateKey]map[string][]store.MethodEntry

// implementingTypes is implementingTypesConfirm's memoized entrypoint; see
// memoizeByOwnIdentity's doc.
func (r *Resolver) implementingTypes(ctx context.Context, ifaceNamed *types.Named, iface *types.Interface, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	return memoizeByOwnIdentity(r, ifaceNamed, r.implementingTypesMemo, func() (candidateOccurrences, error) {
		return r.implementingTypesConfirm(ctx, iface, methodNames, diag)
	})
}

// implementingTypesConfirm intersects [store.DB.LookupMethod] candidates
// across every one of methodNames (a real implementer must have all of
// them, so a candidate missing even one is never confirmed), then confirms
// each survivor by comparing each required method's canonical signature
// fingerprint against ifaceNamed's own (see internal/index's
// MethodFingerprint/registerMethodSet and [store.MethodEntry]'s doc) --
// which needs no export-data decode of the candidate at all. That is what
// makes this direction work for an unexported implementer (see the package
// doc's "unexported implementer" note): export data only ever carries
// exported package-scope objects, so a candidate whose type is itself
// unexported used to be dropped here no matter how genuinely it implemented
// the interface, since resolveNamed's lookup against decoded export data
// simply never finds it.
//
// Soundness: types.TypeString of a method's *types.Signature never prints
// its receiver, and MethodFingerprint renders every named type in that
// signature -- including the method's own home package -- by its full
// import path rather than blanking whichever package happens to be
// "current" (see index.fingerprintQualifier's doc). Two methods (an
// interface's declared method, and a candidate's) whose names and canonical
// renderings match are therefore the same method signature by
// construction: an incorrect MATCH would require a genuine collision in
// store.Hash's 64-bit space, the same accepted risk its own doc already
// carries for every other hash this codebase persists (PkgHash, IDHash,
// ContentHash, ...). A concrete type satisfies an interface once it has ALL
// of the interface's methods with matching signatures; it may freely have
// MORE methods besides, so -- unlike implementedInterfaces, the reverse
// direction (see its own doc for why that one keeps the decode-based
// confirmation instead) -- there is no "does the candidate also require
// extra methods" concern to account for here: comparing exactly iface's own
// methodNames is already a complete check, so fingerprint confirmation is
// authoritative on its own rather than a mere fast path.
//
// A candidate only falls back to the pre-fix decode-and-types.Implements
// confirmation when fingerprint confirmation cannot be trusted for it: one
// of the candidate's own recorded fingerprints is 0 (unknown) or does not
// match iface's -- which can mean either "genuinely does not implement" or
// "the index has a stale entry from a since-changed signature" (see
// candidateOccurrences' doc), so it is never treated as a confirmed
// rejection on its own. ctx is checked once per candidate that reaches the
// decode fallback: a canceled query stops before decoding the next
// candidate's export data (the expensive part of this loop) instead of
// running to completion regardless.
func (r *Resolver) implementingTypesConfirm(ctx context.Context, iface *types.Interface, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	ifaceFPs := r.interfaceFingerprints(iface)

	candidates, err := r.candidatesByAllMethods(ctx, methodNames, index.KindType, diag)
	if err != nil {
		return nil, err
	}

	out := make(candidateOccurrences, len(candidates))
	for key, byName := range candidates {
		confirmed, err := r.fingerprintsConfirm(ctx, byName, methodNames, ifaceFPs)
		if err != nil {
			return nil, err
		}
		if confirmed {
			out[key] = byName
			diag.survivors++
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cname, _, _, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
		if err != nil {
			if !errors.Is(err, errSymbolNotFound) {
				return nil, err
			}
			diag.skipCandidate(key, err)
			continue
		}
		cpath, ok := r.pkgPathByHash[key.PkgHash]
		if !ok {
			diag.skipCandidate(key, errUnknownDefiningPackage)
			continue
		}
		cnamed, err := r.resolveNamed(ctx, cpath, cname)
		if err != nil {
			diag.skip(cpath, cname, err)
			continue
		}
		if !types.Implements(types.NewPointer(cnamed), iface) {
			diag.fingerprintMismatch++
			continue
		}
		out[key] = byName
		diag.survivors++
	}
	return out, nil
}

// fingerprintsConfirm reports whether byName -- one candidate's recorded
// store.MethodEntry occurrences, per method name (see candidateOccurrences'
// doc) -- has, for every name in methodNames, at least one occurrence whose
// Fingerprint matches ifaceFPs' entry for that same name (see
// sameSignature) and is non-zero; 0 is an unknown signature, which confirms
// nothing. candidatesByAllMethods already guarantees byName has SOME
// occurrence for every name in methodNames; this only asks whether any of
// them actually matches.
func (r *Resolver) fingerprintsConfirm(ctx context.Context, byName map[string][]store.MethodEntry, methodNames []string, ifaceFPs map[string]uint64) (bool, error) {
	for _, name := range methodNames {
		want, ok := ifaceFPs[name]
		if !ok || want == 0 {
			return false, nil
		}
		matched, err := r.anyFingerprintMatches(ctx, byName[name], want)
		if err != nil || !matched {
			return false, err
		}
	}
	return true, nil
}

func (r *Resolver) anyFingerprintMatches(ctx context.Context, entries []store.MethodEntry, want uint64) (bool, error) {
	for _, e := range entries {
		if e.Fingerprint == 0 {
			continue
		}
		same, err := r.sameSignature(ctx, want, e.Fingerprint)
		if err != nil || same {
			return same, err
		}
	}
	return false, nil
}

// genericSatisfies decides whether the type recv has every method of want
// where one of the signatures mentions type parameters, which types.Implements
// cannot compare: decided is false where none does.
func (r *Resolver) genericSatisfies(ctx context.Context, recv candidateKey, want []store.MethodSymbolEntry) (satisfies, decided bool, err error) {
	have, err := r.ownMethodEntries(ctx, recv.PkgHash, recv.TypeSymbolIDHash)
	if errors.Is(err, store.ErrNotFound) {
		return false, false, nil // a receiver outside the workspace
	}
	if err != nil {
		return false, false, err
	}
	byName := make(map[string]store.MethodEntry, len(have))
	for _, m := range have {
		byName[m.Name] = m.Entry
		decided = decided || sigmatch.Generic(m.Entry.Fingerprint)
	}
	for _, m := range want {
		decided = decided || sigmatch.Generic(m.Entry.Fingerprint)
	}
	if !decided || len(want) == 0 {
		return false, false, nil
	}
	for _, m := range want {
		h, ok := byName[m.Name]
		if !ok || !token.IsExported(m.Name) && h.MethodPkgHash != m.Entry.MethodPkgHash {
			return false, true, nil
		}
		same, err := r.matchingSignature(ctx, m.Entry.Fingerprint, h.Fingerprint)
		if err != nil || !same {
			return false, true, err
		}
	}
	return true, true, nil
}

// candidateMethodSymbol picks byName's own recorded occurrence for
// methodName -- one confirmed implementer's store.MethodEntry data (see
// candidateOccurrences' doc) -- and resolves it directly to a
// resolvedSymbol: MethodPkgHash/MethodIDHash already identify the method's
// own declaration (see store.MethodEntry's doc), computed once at index
// time by internal/index's methodEntrySelf, so no export data or live
// *types.Named is needed here at all, which also makes it work for an
// unexported implementer.
func candidateMethodSymbol(byName map[string][]store.MethodEntry, methodName string) (resolvedSymbol, bool) {
	entries := byName[methodName]
	// error.Error, recorded as package 0, has no symbol.
	if len(entries) == 0 || entries[0].MethodPkgHash == 0 {
		return resolvedSymbol{}, false
	}
	e := entries[0]
	return resolvedSymbol{PkgHash: e.MethodPkgHash, IDHash: e.MethodIDHash, Kind: index.KindMethod, Name: methodName}, true
}

// methodInterfaces is interfacesImplementedByTarget's method-granular
// counterpart, for an implementation query on named's methodName method
// itself rather than on named's name: it returns each satisfied
// interface's matching method location instead of the interface's own
// declaration location.
func (r *Resolver) methodInterfaces(ctx context.Context, named *types.Named, methodName string) ([]Location, error) {
	syms, err := r.methodInterfaceSymbols(ctx, named, methodName)
	if err != nil {
		return nil, err
	}
	return r.locationsOfSymbols(ctx, syms)
}

// methodInterfaceSymbols is methodInterfaces' resolvedSymbol counterpart:
// every satisfied interface's matching method as a resolvedSymbol rather
// than its declaration Location.
//
// When methodName is a method a satisfied interface only has via embedding
// the builtin error (e.g. querying "Implementation" on a concrete type's
// own Error method, where the satisfied interface is `interface { error;
// ... }`), candidateMethodSymbol returns no match for that interface: the
// universe's own error.Error has no declaring package and so no location in
// the workspace to point at. This only affects the method-granular query;
// querying "Implementation" on the concrete type's own name still finds the
// interface.
func (r *Resolver) methodInterfaceSymbols(ctx context.Context, named *types.Named, methodName string) ([]resolvedSymbol, error) {
	ms := types.NewMethodSet(types.NewPointer(named))
	names := make([]string, ms.Len())
	for i := 0; i < ms.Len(); i++ {
		names[i] = ms.At(i).Obj().Name()
	}

	diag := newImplDiag(names)
	ifaces, err := r.implementedInterfaces(ctx, named, names, diag)
	if err != nil {
		return nil, err
	}
	var out []resolvedSymbol
	for _, byName := range ifaces {
		sym, ok := candidateMethodSymbol(byName, methodName)
		if !ok {
			continue
		}
		out = append(out, sym)
	}
	if len(out) == 0 {
		r.logImplDiag(fmt.Sprintf("interfaces satisfied by %s.%s", named.Obj().Name(), methodName), diag)
	}
	return out, nil
}

// implementedInterfaces is implementedInterfacesConfirm's memoized
// entrypoint; see memoizeByOwnIdentity's doc.
func (r *Resolver) implementedInterfaces(ctx context.Context, named *types.Named, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	return memoizeByOwnIdentity(r, named, r.implementedInterfacesMemo, func() (candidateOccurrences, error) {
		return r.implementedInterfacesConfirm(ctx, named, methodNames, diag)
	})
}

// implementedInterfacesConfirm unions [store.DB.LookupMethod] candidates
// across every name in methodNames (an interface named satisfies must have
// at least one method named also has), then confirms each survivor via
// confirmImplementedInterfaceCandidate -- which also rejects the interfaces
// the first pass over-approximated -- returning the ones that pass
// alongside their store.MethodEntry occurrences (see candidateOccurrences'
// doc), the same shape implementingTypesConfirm's callers already work
// with.
//
// Unlike implementingTypesConfirm's interface -> implementers direction,
// candidate gathering here stays name-based rather than fingerprint-based:
// unioning only named's own method names finds every candidate interface
// that shares AT LEAST ONE name with named, but never rules out a candidate
// that additionally requires some OTHER method named does not have -- only
// fully decoding the candidate's own method set (via resolveNamed, then
// types.Implements) answers that in the general case. Fingerprint-confirming
// this direction's candidate GATHERING soundly would need an index of each
// interface's TOTAL method count (or full name set) to bound it, which is
// disproportionate scope for a direction the reported bug never actually
// implicated. ctx is checked once per candidate, mirroring
// implementingTypesConfirm's decode fallback.
func (r *Resolver) implementedInterfacesConfirm(ctx context.Context, named *types.Named, methodNames []string, diag *implDiag) (candidateOccurrences, error) {
	candidates, err := r.candidatesByAnyMethod(ctx, methodNames, index.KindInterface, diag)
	if err != nil {
		return nil, err
	}
	recvKey, haveRecvKey := selfCandidateKey(named)
	resolveReceiver := func() (*types.Named, bool) { return named, true }

	out := make(candidateOccurrences, len(candidates))
	for key, byName := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !haveRecvKey {
			// named has no package (the predeclared scope): structurally
			// impossible for a real workspace type reaching this call (see
			// selfCandidateKey's doc), but skip rather than confirm against
			// a meaningless zero key.
			continue
		}
		confirmed, err := r.confirmImplementedInterfaceCandidate(ctx, recvKey, resolveReceiver, key, diag)
		if err != nil {
			return nil, err
		}
		if confirmed {
			out[key] = byName
		}
	}
	diag.survivors += len(out)
	return out, nil
}

// locationsOfSymbols resolves each of syms to its declaration Location via
// symbolByHash, silently dropping any that no longer resolve (e.g. a
// candidate whose package fell out of the indexed workspace between the
// symbol lookup and this call), and returns them deduplicated and sorted.
// Deduplication matters here specifically: two distinct implementers can
// resolve the SAME method name to the identical underlying declaration --
// e.g. a helper type that both (a) gets embedded into some implementer,
// contributing this method to it by promotion, and (b) happens to satisfy
// the interface entirely on its own too -- so the candidate list this
// builds from can legitimately contain two different concrete types whose
// resolvedSymbol for methodName is nonetheless the same Func. A symbolByHash
// error other than errSymbolNotFound (i.e. ctx was canceled or timed out) is
// never among those silently-dropped cases -- it aborts the whole call
// instead, so a canceled query never comes back looking like a merely
// smaller result.
func (r *Resolver) locationsOfSymbols(ctx context.Context, syms []resolvedSymbol) ([]Location, error) {
	var out []Location
	for _, s := range syms {
		loc, err := r.declarationOfSymbol(ctx, s)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				continue
			}
			return nil, err
		}
		out = append(out, loc)
	}
	out = dedupeLocations(out)
	sortLocations(out)
	return out, nil
}

// candidatesByAllMethods returns, for every candidate of kind wantKind that
// has ALL of methodNames recorded (intersection), its store.MethodEntry
// occurrences per name (see candidateOccurrences' doc): a sound, name-based
// shortlist for "does this candidate implement an interface with these
// methods".
func (r *Resolver) candidatesByAllMethods(ctx context.Context, methodNames []string, wantKind uint8, diag *implDiag) (candidateOccurrences, error) {
	result := make(candidateOccurrences)
	for i, name := range methodNames {
		set, err := r.methodEntriesOfKind(ctx, name, wantKind, diag)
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

// candidatesByAnyMethod returns, for every candidate of kind wantKind that
// has AT LEAST ONE of methodNames recorded (union), its store.MethodEntry
// occurrences per name it does have: a sound, name-based shortlist for
// "does this candidate's interface consist only of methods this type has".
func (r *Resolver) candidatesByAnyMethod(ctx context.Context, methodNames []string, wantKind uint8, diag *implDiag) (candidateOccurrences, error) {
	result := make(candidateOccurrences)
	for _, name := range methodNames {
		set, err := r.methodEntriesOfKind(ctx, name, wantKind, diag)
		if err != nil {
			return nil, err
		}
		for k, entries := range set {
			if result[k] == nil {
				result[k] = make(map[string][]store.MethodEntry)
			}
			result[k][name] = entries
		}
	}
	return result, nil
}

// ownEntriesCache holds, for one lookup, the method entries each candidate
// type currently records.
type ownEntriesCache map[candidateKey][]store.MethodSymbolEntry

// methodEntryIsCurrent reports whether the method e names is still part of
// its type: the method's own definition must be in the facts, or, for one
// promoted from a dependency, which the facts do not cover, the type must
// still record e.
func (r *Resolver) methodEntryIsCurrent(ctx context.Context, own ownEntriesCache, methodName string, e store.MethodEntry) (bool, error) {
	// error's method, which no package declares, is recorded as package 0.
	if _, dep := r.dependencyPath(e.MethodPkgHash); !dep && e.MethodPkgHash != 0 {
		_, kind, _, err := r.symbolByHash(ctx, e.MethodPkgHash, e.MethodIDHash)
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return kind == index.KindMethod, nil
	}
	key := candidateKey{PkgHash: e.PkgHash, TypeSymbolIDHash: e.TypeSymbolIDHash}
	entries, ok := own[key]
	if !ok {
		var err error
		if entries, err = r.ownMethodEntries(ctx, key.PkgHash, key.TypeSymbolIDHash); err != nil {
			return false, err
		}
		own[key] = entries
	}
	return slices.ContainsFunc(entries, func(m store.MethodSymbolEntry) bool {
		return m.Name == methodName && m.Entry == e
	}), nil
}

// methodEntriesOfKind returns every store.MethodEntry [store.DB.LookupMethod]
// records for methodName whose receiver/interface type has kind wantKind,
// grouped by candidateKey (see its doc for why a bare MethodEntry cannot
// serve as that grouping key once it carries per-method fields).
//
// Both the candidate type (e.PkgHash/e.TypeSymbolIDHash) and the method
// itself (e.MethodPkgHash/e.MethodIDHash) are re-checked against the
// CURRENT facts index before an entry is trusted: applyIndexEntries's
// posting lists are append-only (a stale entry from a since-changed
// signature is "never removed", see its doc), which used to be harmless
// because decode-time types.Implements always re-confirmed against live
// data regardless of what the name-based first pass over-approximated. Now
// that implementingTypes can confirm a candidate from Fingerprint alone
// (see its doc), a stale entry left behind by, say, removing a method
// entirely (the method's own definition — and so its MethodIDHash — no
// longer resolves in its package's current facts, even though the
// candidate TYPE itself still exists) must be filtered out HERE, at the
// same sound first pass, rather than surviving into a confirmation step
// that no longer necessarily decodes anything to catch it.
func (r *Resolver) methodEntriesOfKind(ctx context.Context, methodName string, wantKind uint8, diag *implDiag) (map[candidateKey][]store.MethodEntry, error) {
	entries, err := r.db.LookupMethod(ctx, methodName)
	if err != nil {
		return nil, err
	}
	diag.recordLookup(methodName, len(entries))
	set := make(map[candidateKey][]store.MethodEntry, len(entries))
	own := make(ownEntriesCache)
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
		if kind != wantKind {
			continue
		}
		live, err := r.methodEntryIsCurrent(ctx, own, methodName, e)
		if err != nil {
			return nil, err
		}
		if !live {
			continue
		}
		k := candidateKey{PkgHash: e.PkgHash, TypeSymbolIDHash: e.TypeSymbolIDHash}
		set[k] = append(set[k], e)
	}
	return set, nil
}

// implDiag accumulates per-query diagnostics for an implementation query,
// so that when its final result comes back empty, logImplDiag can explain
// why -- the client's own view of an empty result is otherwise identical
// whether that means "genuinely no implementers" or a resolution step
// silently failing along the way. This is what closed the exact gap a real
// monorepo report hit: an interface whose method signatures reference a
// module dependency's type (gorm.io/gorm's *gorm.DB) kept answering "no
// implementation found" with nothing in the server log explaining why --
// every candidate's resolveNamed call was failing to decode that
// dependency's export data, silently dropped by a bare `continue`. Nothing
// here is client-visible; see Resolver.SetLogger.
type implDiag struct {
	methodNames         []string       // the interface/type's own method set, in query order
	perName             map[string]int // LookupMethod's raw candidate count per method name, before kind filtering
	skipped             []string       // "pkgPath.name: err" for each candidate whose export data failed to decode (the decode-fallback path only -- see implementingTypes/implementedInterfaces)
	survivors           int            // candidates confirmed (by fingerprint or by types.Implements), across every implementingTypes/implementedInterfaces call this diag was threaded through
	fingerprintMismatch int            // implementingTypes candidates whose fingerprints did not confirm a match and, after falling back to decoding them, types.Implements also said no -- distinct from skipped: this candidate WAS resolvable, it just genuinely does not implement
}

// newImplDiag starts an implDiag for a query over methodNames.
func newImplDiag(methodNames []string) *implDiag {
	return &implDiag{methodNames: methodNames, perName: make(map[string]int, len(methodNames))}
}

// recordLookup records name's raw LookupMethod candidate count.
func (d *implDiag) recordLookup(name string, count int) {
	d.perName[name] = count
}

// skip records that pkgPath's name candidate was dropped because its
// export data could not be decoded -- implementingTypes/implementedInterfaces
// call this in place of the bare `continue` they used to silently take.
func (d *implDiag) skip(pkgPath, name string, err error) {
	d.skipped = append(d.skipped, fmt.Sprintf("%s.%s: %v", pkgPath, name, err))
}

// errUnknownDefiningPackage is skipCandidate's reason when key's own
// r.pkgPathByHash lookup misses: normally impossible for a genuinely
// current LookupMethod candidate (r.pkgPathByHash is built from the same
// snapshot the facts index was built against), so this only fires for the
// same slim raciness window applyIndexEntries's own append-only posting
// list already tolerates elsewhere (see methodEntriesOfKind's doc).
var errUnknownDefiningPackage = errors.New("unknown defining package")

// skipCandidate records that key -- one candidate the sound name-based
// first pass already shortlisted -- was dropped before confirmation could
// even be attempted, because its own type-name symbol (symbolByHash) or
// defining package (r.pkgPathByHash) could not be resolved. This is
// implementingTypes/implementedInterfaces/confirmSupertypeCandidate/
// confirmSubtypeCandidate's counterpart to skip above, for the resolution
// step that comes before the one skip already covers: a decode failure
// (skip) at least identifies WHICH package/name it was; this fires when
// that identification itself is what failed, and so records key's raw hash
// pair instead.
func (d *implDiag) skipCandidate(key candidateKey, err error) {
	d.skipped = append(d.skipped, fmt.Sprintf("pkg#%x/sym#%x: %v", key.PkgHash, key.TypeSymbolIDHash, err))
}

// logImplDiag emits diag's summary via r.logger (a no-op if unset; see
// SetLogger) for queryDesc's empty result: one line of counts always, plus
// a second line listing every export-data decode failure only when there
// was at least one -- the specific, actionable signal for the monorepo
// symptom implDiag's own doc describes. Two lines at most, and only when a
// query already came back empty, keeps this from ever becoming log noise
// on the overwhelmingly common non-empty path.
//
// fingerprint-mismatches is reported distinctly from the second line's
// undecodable-skip count (see implDiag's doc): the former means a candidate
// was resolved and genuinely rejected (fingerprint or, after falling back,
// types.Implements said no), the latter means resolution itself failed
// before any confirmation could run at all -- collapsing the two would
// re-hide exactly the distinction the original monorepo report needed.
func (r *Resolver) logImplDiag(queryDesc string, diag *implDiag) {
	if r.logger == nil {
		return
	}
	r.logger.Printf("xref: %s found no results: methods=%v lookup-candidates-by-name=%v post-confirmation-survivors=%d fingerprint-mismatches=%d",
		queryDesc, diag.methodNames, diag.perName, diag.survivors, diag.fingerprintMismatch)
	if len(diag.skipped) > 0 {
		r.logger.Printf("xref: %s: %d candidate(s) skipped, export data undecodable: %s",
			queryDesc, len(diag.skipped), strings.Join(diag.skipped, "; "))
	}
}
