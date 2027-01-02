package xref

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/index"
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
	enterPhase(ctx, "sortDedup")
	return sortedUniqueLocations(append(refs, out...)), nil
}

// sortedUniqueLocations sorts locs in place and removes identical spans.
func sortedUniqueLocations(locs []Location) []Location {
	sortLocations(locs)
	return slices.Compact(locs)
}

// locationsForAll collects the unsorted references to wanted from the
// reverse index. Each lookup reads only packages that recorded a use.
func (r *Resolver) locationsForAll(ctx context.Context, wanted []resolvedSymbol) ([]Location, error) {
	var out []Location
	for _, w := range wanted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var err error
		out, err = r.appendPostings(ctx, out, w.PkgHash, w.IDHash)
		if err != nil {
			return nil, err
		}
	}

	return out, nil
}

// appendPostings appends every location referencing the symbol identified by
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
func (r *Resolver) appendPostings(ctx context.Context, out []Location, targetPkgHash, targetIDHash uint64) ([]Location, error) {
	recs, err := r.postingRecords(ctx, targetPkgHash, targetIDHash)
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		for _, loc := range rec.Locations {
			out = append(out, Location{File: absPath(r.root, loc.File, r.relative), Line: loc.Line, Col: loc.Col, EndCol: loc.EndCol})
		}
		addUnit(ctx, rec.Bytes, len(rec.Locations))
	}
	return out, nil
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

func sortLocations(locs []Location) {
	slices.SortFunc(locs, func(a, b Location) int {
		if order := strings.Compare(a.File, b.File); order != 0 {
			return order
		}
		if order := cmp.Compare(a.Line, b.Line); order != 0 {
			return order
		}
		if order := cmp.Compare(a.Col, b.Col); order != 0 {
			return order
		}
		return cmp.Compare(a.EndCol, b.EndCol)
	})
}
