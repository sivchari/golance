package xref

// This file lets a query span several indexes of the same source, such as
// one per module: the index where the query starts names the symbol, the one
// indexing its declaring package describes it, and each contributes the uses
// and implementations it recorded.

import (
	"context"
	"errors"
	"slices"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/sigmatch"
	"github.com/sivchari/golance/internal/store"
)

// Symbol identifies a declared symbol in a form that indexes over the same
// source agree on.
type Symbol struct {
	PkgPath string
	PkgHash uint64
	IDHash  uint64
	// Kind and Name are zero until an index declaring the symbol fills them
	// in (see Declaration).
	Kind uint8
	Name string
}

// MethodSet is a type's methods as the index declaring the type recorded
// them.
type MethodSet struct {
	isInterface bool
	entries     []store.MethodSymbolEntry
}

// Counterpart is a type on the other side of an interface satisfaction: an
// implementation of an interface, or an interface a concrete type satisfies.
type Counterpart struct {
	Type Symbol
	// Methods are the counterpart's methods matching the queried set, by name.
	Methods map[string]Symbol
}

// SymbolAt returns the symbol declared or referred to at (file, line, col).
func (r *Resolver) SymbolAt(ctx context.Context, file string, line, col int) (Symbol, error) {
	l, c, err := toUint32Pos(line, col)
	if err != nil {
		return Symbol{}, err
	}
	target, err := r.resolveAt(ctx, file, l, c)
	if err != nil {
		return Symbol{}, err
	}
	return r.symbolOf(target), nil
}

func (r *Resolver) symbolOf(s resolvedSymbol) Symbol {
	return Symbol{PkgPath: r.pkgPathForHash(s.PkgHash), PkgHash: s.PkgHash, IDHash: s.IDHash, Kind: s.Kind, Name: s.Name}
}

// Declaration returns sym completed from this index and where it is declared,
// ok=false if this index does not have its declaring package.
func (r *Resolver) Declaration(ctx context.Context, sym Symbol) (Symbol, Location, bool, error) {
	name, kind, loc, err := r.symbolByHash(ctx, sym.PkgHash, sym.IDHash)
	if errors.Is(err, errSymbolNotFound) {
		return sym, Location{}, false, nil
	}
	if err != nil {
		return sym, Location{}, false, err
	}
	sym.Name, sym.Kind = name, kind
	return sym, loc, true, nil
}

// Uses returns the references to any of syms this index recorded.
func (r *Resolver) Uses(ctx context.Context, syms []Symbol) ([]Location, error) {
	wanted := make([]resolvedSymbol, len(syms))
	for i, s := range syms {
		wanted[i] = resolvedSymbol{PkgHash: s.PkgHash, IDHash: s.IDHash}
	}
	locs, err := r.locationsForAll(ctx, wanted)
	if err != nil {
		return nil, err
	}
	return dedupeLocations(locs), nil
}

// Corresponding returns the methods on the other side of an interface
// satisfaction from the method sym, among the types this index has (see
// References). sym must be declared here.
func (r *Resolver) Corresponding(ctx context.Context, sym Symbol) ([]Symbol, error) {
	found, err := r.correspondingMethodSymbols(r.pinExportCache(ctx), resolvedSymbol{PkgHash: sym.PkgHash, IDHash: sym.IDHash, Kind: sym.Kind, Name: sym.Name})
	if err != nil {
		// As in References: the symbol's own uses do not depend on this.
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if r.logger != nil {
			r.logger.Printf("xref: %s: corresponding methods unavailable: %v", sym.Name, err)
		}
		return nil, nil
	}
	out := make([]Symbol, len(found))
	for i, f := range found {
		out[i] = r.symbolOf(f)
	}
	return out, nil
}

// EmbeddedFields returns the fields that embedding a type at any of uses
// declares, which a rename of the type renames too.
func (r *Resolver) EmbeddedFields(ctx context.Context, uses []Location) ([]Symbol, error) {
	fields, err := r.embeddedFieldSymbols(ctx, uses)
	if err != nil {
		return nil, err
	}
	out := make([]Symbol, len(fields))
	for i, f := range fields {
		out[i] = r.symbolOf(f)
	}
	return out, nil
}

// MethodSetOf returns the method set of the type sym names, or of its
// receiver's type if sym is a method. ok is false if this index cannot
// compare it: it does not declare sym, the type has no methods, or it is
// generic.
func (r *Resolver) MethodSetOf(ctx context.Context, sym Symbol) (MethodSet, bool, error) {
	key := candidateKey{PkgHash: sym.PkgHash, TypeSymbolIDHash: sym.IDHash}
	if sym.Kind == index.KindMethod {
		receiver, ok, err := r.methodReceiverKey(ctx, resolvedSymbol{PkgHash: sym.PkgHash, IDHash: sym.IDHash, Kind: sym.Kind, Name: sym.Name})
		if err != nil || !ok {
			return MethodSet{}, false, err
		}
		key = receiver
	}
	typ, _, ok, err := r.Declaration(ctx, Symbol{PkgHash: key.PkgHash, IDHash: key.TypeSymbolIDHash})
	if err != nil || !ok || typ.Kind != index.KindType && typ.Kind != index.KindInterface {
		return MethodSet{}, false, err
	}
	entries, err := r.ownMethodEntries(ctx, key.PkgHash, key.TypeSymbolIDHash)
	// A signature mentioning type parameters is compared through its text,
	// which only the index it was recorded in holds.
	generic := func(e store.MethodSymbolEntry) bool { return sigmatch.Generic(e.Entry.Fingerprint) }
	if err != nil || len(entries) == 0 || slices.ContainsFunc(entries, generic) {
		return MethodSet{}, false, err
	}
	return MethodSet{isInterface: typ.Kind == index.KindInterface, entries: entries}, true, nil
}

// Counterparts returns the types of this index implementing set, if it is an
// interface's, or else the interfaces that set satisfies. It compares method
// fingerprints only, so generic types are not found.
func (r *Resolver) Counterparts(ctx context.Context, set MethodSet) ([]Counterpart, error) {
	names := methodSymbolEntryNames(set.entries)
	want := make(map[string]uint64, len(set.entries))
	for _, e := range set.entries {
		want[e.Name] = e.Entry.Fingerprint
	}
	wantKind, gather := index.KindType, r.candidatesByAllMethods
	if !set.isInterface {
		wantKind, gather = index.KindInterface, r.candidatesByAnyMethod
	}
	candidates, err := gather(ctx, names, wantKind, newImplDiag(names))
	if err != nil {
		return nil, err
	}

	var out []Counterpart
	for key, byName := range candidates {
		var methods map[string]Symbol
		if set.isInterface {
			methods, err = r.implementerMethods(ctx, byName, names, want)
		} else {
			methods, err = r.satisfiedMethods(ctx, key, want)
		}
		if err != nil {
			return nil, err
		}
		if len(methods) == 0 {
			continue
		}
		typ, _, ok, err := r.Declaration(ctx, Symbol{PkgPath: r.pkgPathForHash(key.PkgHash), PkgHash: key.PkgHash, IDHash: key.TypeSymbolIDHash})
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, Counterpart{Type: typ, Methods: methods})
		}
	}
	return out, nil
}

// implementerMethods returns a candidate type's methods matching the wanted
// interface's names and fingerprints, nil if it does not implement it.
func (r *Resolver) implementerMethods(ctx context.Context, byName map[string][]store.MethodEntry, names []string, want map[string]uint64) (map[string]Symbol, error) {
	confirmed, err := r.fingerprintsConfirm(ctx, byName, names, want)
	if err != nil || !confirmed {
		return nil, err
	}
	methods := make(map[string]Symbol, len(names))
	for _, name := range names {
		if len(byName[name]) > 0 {
			methods[name] = r.methodSymbol(name, byName[name][0])
		}
	}
	return methods, nil
}

// satisfiedMethods returns the methods of the interface key names if have, a
// type's method fingerprints by name, satisfies all of them, else nil.
func (r *Resolver) satisfiedMethods(ctx context.Context, key candidateKey, have map[string]uint64) (map[string]Symbol, error) {
	entries, err := r.ownMethodEntries(ctx, key.PkgHash, key.TypeSymbolIDHash)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	methods := make(map[string]Symbol, len(entries))
	for _, e := range entries {
		if e.Entry.Fingerprint == 0 || have[e.Name] != e.Entry.Fingerprint {
			return nil, nil
		}
		methods[e.Name] = r.methodSymbol(e.Name, e.Entry)
	}
	return methods, nil
}

func (r *Resolver) methodSymbol(name string, e store.MethodEntry) Symbol {
	return Symbol{PkgPath: r.pkgPathForHash(e.MethodPkgHash), PkgHash: e.MethodPkgHash, IDHash: e.MethodIDHash, Kind: index.KindMethod, Name: name}
}
