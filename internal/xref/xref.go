package xref

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// toUint32Pos converts line and col — always non-negative in practice, an
// LSP client's own byte-offset-derived position (see
// internal/server.xrefPosition) — to the uint32 coordinates resolveAt
// takes, erroring instead of silently wrapping around if either is
// somehow negative.
func toUint32Pos(line, col int) (uint32, uint32, error) {
	if line < 0 {
		return 0, 0, fmt.Errorf("xref: negative line %d", line)
	}
	if line > math.MaxUint32 {
		return 0, 0, fmt.Errorf("xref: line %d exceeds uint32 range", line)
	}
	if col < 0 {
		return 0, 0, fmt.Errorf("xref: negative col %d", col)
	}
	if col > math.MaxUint32 {
		return 0, 0, fmt.Errorf("xref: col %d exceeds uint32 range", col)
	}
	return uint32(line), uint32(col), nil
}

// Definition returns the declaration location of the symbol at (file, line,
// col). If the cursor is already on the declaration, it resolves to itself.
func (r *Resolver) Definition(ctx context.Context, file string, line, col int) ([]Location, error) {
	l, c, err := toUint32Pos(line, col)
	if err != nil {
		return nil, err
	}
	target, err := r.resolveAt(ctx, file, l, c)
	if err != nil {
		return nil, err
	}
	_, _, loc, err := r.symbolByHash(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		if !errors.Is(err, errSymbolNotFound) {
			return nil, err
		}
		if target.Name == "" {
			return nil, ErrNotRecorded // nothing is known of it, not even its name
		}
		return nil, fmt.Errorf("xref: definition of %s not found in its own package facts", target.Name)
	}
	return []Location{loc}, nil
}

// References returns every reference to the symbol at (file, line, col),
// searching only the union of the defining package's (and, for a method,
// every corresponding method's own defining package's) reverse-dependency
// closures (see package doc and locationsForAll). includeDecl controls
// whether the declaration itself is included.
//
// The identifier of an embedded field is both a use of the type and the
// definition of a field; a query there is about the field, as gopls's is.
//
// When the symbol is a method, the result also includes references to its
// corresponding method on "the other side" of an interface-satisfaction
// relationship (see correspondingMethodSymbols), in both directions:
//
//   - Interface method -> every workspace implementer's matching method
//     (methodImplementationSymbolsByKey): a call through a concretely-typed
//     value resolves to the concrete method's own SymbolID, not the
//     interface method's.
//   - Concrete method -> every workspace interface it satisfies that
//     declares a method by this name (interfacesSatisfiedByMethodByKey): a call
//     through an interface-typed value resolves to the interface method's
//     own SymbolID, not the concrete method's.
//
// A symbol declared in a dependency, which needs WithDependencies, is
// searched as gopls searches it: its declaration, the uses in its own
// package and those in the workspace, not those in other dependencies.
//
// Either way, exact-SymbolID matching alone would otherwise miss every such
// call site, even though it is exactly the kind of call gopls's own
// References treats as a reference to "the same" method. The concrete ->
// interfaces direction used to be omitted here as too expensive (unioning
// LookupMethod candidates across a concrete type's entire method set), but
// interfacesSatisfiedByMethodByKey bounds candidate gathering to a single
// posting list -- this method's own name -- instead, removing that cost;
// see its doc for the full reasoning. Declarations of those corresponding
// methods are never added (includeDecl only ever controls target's own
// declaration), matching Definition's existing "one symbol, one
// declaration" behavior.
func (r *Resolver) References(ctx context.Context, file string, line, col int, includeDecl bool) ([]Location, error) {
	ctx = r.pinExportCache(ctx)
	l, c, err := toUint32Pos(line, col)
	if err != nil {
		return nil, err
	}
	enterPhase(ctx, "resolve")
	target, dep, err := r.resolveWithDependency(ctx, file, l, c, true)
	if err != nil {
		return nil, err
	}
	if dep != nil {
		return r.dependencyReferences(ctx, target, dep, includeDecl)
	}

	wanted := []resolvedSymbol{target}
	if target.Kind == index.KindMethod {
		corresponding, err := r.correspondingMethodSymbols(ctx, target)
		if err != nil {
			// target's own direct postings (below) do not depend on this
			// lookup at all, so a failure here -- e.g. the receiver's
			// export data cannot be decoded, structurally impossible for
			// an unexported type or a _test.go-only declaration -- must
			// not fail the whole call over a part it was never going to
			// be able to answer.
			if r.logger != nil {
				r.logger.Printf("xref: %s: corresponding methods unavailable: %v", target.Name, err)
			}
		} else {
			wanted = append(wanted, corresponding...)
		}
	}

	var out []Location
	if includeDecl {
		_, _, loc, err := r.symbolByHash(ctx, target.PkgHash, target.IDHash)
		if err != nil {
			if !errors.Is(err, errSymbolNotFound) {
				return nil, err
			}
			// target's own declaration is not itself indexed — always the
			// case for a standard-library or module dependency symbol,
			// since the facts index only ever covers root (workspace)
			// packages (see resolveRefTarget's doc). The declaration
			// location genuinely cannot be answered from the facts index
			// here; proceed with the reference search below rather than
			// failing the whole call over a part it was never going to be
			// able to answer (a caller that specifically needs the
			// declaration itself, e.g. Definition, resolves it through a
			// different, decode-based path instead).
		} else {
			out = append(out, loc)
		}
	}

	enterPhase(ctx, "closureWalk")
	refs, err := r.locationsForAll(ctx, wanted)
	if err != nil {
		return nil, err
	}
	out = append(out, refs...)

	enterPhase(ctx, "sortDedup")
	out = dedupeLocations(out)
	sortLocations(out)
	return out, nil
}

// dedupeLocations removes duplicate Locations (comparing every field),
// preserving the first occurrence's position otherwise. References can
// merge several independently-sorted location lists (target's own plus one
// per corresponding method), so a location that -- however unlikely --
// turns up in more than one of them must still be reported only once.
func dedupeLocations(locs []Location) []Location {
	seen := make(map[Location]bool, len(locs))
	out := locs[:0]
	for _, l := range locs {
		if seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	return out
}

// locationsForAll collects every location referencing any symbol in wanted,
// via one [store.DB.PostingsFor] prefix scan per wanted symbol: each scan
// costs work proportional to that symbol's own result size (how many
// packages reference it, and how many locations each contributes), not to
// the number of packages that COULD reference it — the reverse reference
// index (internal/store's bucketRefPostings) is keyed by (targetPkgHash,
// targetIDHash, srcPkgHash) precisely so this lookup never has to fall back
// to scanning every unit in wanted's defining package's reverse-dependency
// closure the way locationsFor's predecessor did.
//
// A single physical reference location can only ever be posted under ONE
// wanted symbol's key (store.Ref/store.PostingEntry both carry exactly one
// (ToPkgHash, ToSymbolIDHash) target), so unioning every wanted symbol's own
// results here can never introduce a duplicate the way merging overlapping
// closure walks used to risk — no additional internal dedup is needed
// beyond References' own top-level dedupeLocations, which exists for a
// different reason (folding in the declaration location).
//
// ctx is checked once per wanted symbol (rather than per posting record):
// wanted is always small (References' own target plus, for a method, its
// corresponding-method symbols — see References' doc), so this is a
// lighter-weight cancellation point than the old per-closure-unit check,
// not a coarser one.
func (r *Resolver) locationsForAll(ctx context.Context, wanted []resolvedSymbol) ([]Location, error) {
	var out []Location
	for _, w := range wanted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		locs, err := r.postingsFor(ctx, w.PkgHash, w.IDHash)
		if err != nil {
			return nil, err
		}
		out = append(out, locs...)
	}

	sortLocations(out)
	return out, nil
}

// postingsFor returns every location referencing the symbol identified by
// (targetPkgHash, targetIDHash), read directly from [store.DB]'s postings
// index rather than any cached facts blob (see store.DB.PostingsFor's doc):
// a posting is written in the same bbolt transaction as its source
// package's own unit-pointer swap, so this always sees whatever a query's
// own db.GetUnit call would too, with no separate cache to invalidate.
// Reports one AddUnit call per distinct source package's posting record to
// ctx's installed StatsSink -- bytesRead/recordsScanned now mean the
// posting record's own encoded size and location count, the direct
// counterpart of what scanUnitForWanted's predecessor reported per closure
// unit, just at the new path's actual granularity.
func (r *Resolver) postingsFor(ctx context.Context, targetPkgHash, targetIDHash uint64) ([]Location, error) {
	recs, err := r.db.PostingsFor(ctx, targetPkgHash, targetIDHash)
	if err != nil {
		return nil, err
	}
	var out []Location
	for _, rec := range recs {
		for _, loc := range rec.Locations {
			out = append(out, Location{File: absPath(r.root, loc.File, r.relative), Line: loc.Line, Col: loc.Col, EndCol: loc.EndCol})
		}
		addUnit(ctx, rec.Bytes, len(rec.Locations))
	}
	return out, nil
}

// WorkspaceSymbol returns every symbol whose name starts with query
// (case-insensitive), up to defaultWorkspaceSymbolLimit results. ctx is
// checked once per matched name (rather than per idHash under a name): a
// canceled query stops before resolving the next name's matches instead of
// running to completion regardless.
func (r *Resolver) WorkspaceSymbol(ctx context.Context, query string) ([]SymbolInfo, error) {
	matches, err := r.db.LookupNamePrefix(ctx, query)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(matches))
	for n := range matches {
		names = append(names, n)
	}
	sort.Strings(names)

	var out []SymbolInfo
	for _, n := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, idHash := range matches[n] {
			if len(out) >= defaultWorkspaceSymbolLimit {
				return out, nil
			}
			info, ok, err := r.symbolInfoFromIDHash(ctx, idHash)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, info)
			}
		}
	}
	return out, nil
}

const defaultWorkspaceSymbolLimit = 100

// symbolInfoFromIDHash resolves idHash to a SymbolInfo by recovering its
// defining package from the strings recorded via [store.DB.PutSymbolIDString].
func (r *Resolver) symbolInfoFromIDHash(ctx context.Context, idHash uint64) (SymbolInfo, bool, error) {
	strs, err := r.db.SymbolIDStrings(ctx, idHash)
	if err != nil {
		return SymbolInfo{}, false, err
	}
	for _, s := range strs {
		pkgPath, _, ok := splitSymbolID(s)
		if !ok {
			continue
		}
		name, kind, loc, err := r.symbolByHash(ctx, store.Hash(pkgPath), idHash)
		if err != nil {
			if errors.Is(err, errSymbolNotFound) {
				continue
			}
			return SymbolInfo{}, false, err
		}
		return SymbolInfo{Name: name, Kind: kind, Container: pkgPath, Location: loc}, true, nil
	}
	return SymbolInfo{}, false, nil
}

// u32pos converts a go/token.Position's Line or Column (always positive
// for a position go/parser itself produced) to uint32, panicking on the
// same "this should be structurally impossible" grounds as resolver.go's
// u32len.
func u32pos(n int) uint32 {
	if n < 0 || n > math.MaxUint32 {
		panic(fmt.Sprintf("xref: position %d out of uint32 range", n))
	}
	return uint32(n)
}

// embeddedFieldSymbols returns the resolvedSymbol for the promoted field
// implicitly declared at each of locs that names an anonymous struct field
// -- one entry per struct that embeds the renamed type. An embedded type's
// name doubles as that field's own name, so go/types records the same
// identifier both as a use of the type (already among the renamed type's
// own references, hence present in locs) and as the definition of a
// distinct *types.Var field; the latter is what a composite-literal key or
// selector expression using the promoted name actually resolves to, and it
// is never itself among the type's own references (go/types records it as a field of its own).
// Only KindType/KindInterface renames call this, since only a type name can
// be embedded as an anonymous field.
func (r *Resolver) embeddedFieldSymbols(ctx context.Context, locs []Location) ([]resolvedSymbol, error) {
	var out []resolvedSymbol
	for _, loc := range locs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pkgPath, ok := r.pkgPathForFile(loc.File)
		if !ok {
			continue
		}
		pkgHash := store.Hash(pkgPath)
		u, err := r.unitBlob(ctx, pkgHash)
		if err != nil {
			continue
		}
		v, err := store.NewView(u.Facts)
		if err != nil {
			continue
		}
		fileIdx, ok := r.fileIndexOf(v, loc.File)
		if !ok {
			continue
		}
		s, ok := symbolAtPosition(v, fileIdx, loc.Line, loc.Col)
		if !ok || s.Kind() != index.KindField {
			continue
		}
		out = append(out, resolvedSymbol{PkgHash: pkgHash, IDHash: s.IDHash(), Kind: s.Kind(), Name: s.Name()})
	}
	return out, nil
}

func sortLocations(locs []Location) {
	sort.Slice(locs, func(i, j int) bool {
		a, b := locs[i], locs[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Col < b.Col
	})
}
