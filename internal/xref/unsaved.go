package xref

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/sivchari/golance/internal/store"
)

// Unsaved is the facts of the packages holding content the index has not
// recorded. Queries under WithUnsaved read them in place of what the index has
// of those packages.
type Unsaved struct {
	units    map[uint64]store.UnitBlob // by package hash, without export data
	postings map[[2]uint64][]store.PostingRecord
	methods  map[string][]store.MethodEntry
	symbols  map[uint64][]string
	renamed  map[string]string // see index.Unsaved
	names    map[string][]uint64
}

// NewUnsaved indexes units, facts by package hash as [index.Unsaved] returns
// them, the way the index indexes what it records. renamed holds the SymbolIDs
// they write in place of others.
func NewUnsaved(units map[uint64]store.UnitBlob, renamed map[string]string) *Unsaved {
	u := &Unsaved{
		units:    units,
		postings: make(map[[2]uint64][]store.PostingRecord),
		methods:  make(map[string][]store.MethodEntry),
		symbols:  make(map[uint64][]string),
		names:    make(map[string][]uint64),
		renamed:  renamed,
	}
	for pkgHash := range units {
		entries := units[pkgHash].Index
		locs := make(map[[2]uint64][]store.PostingLocation)
		for _, p := range entries.Postings {
			target := [2]uint64{p.TargetPkgHash, p.TargetIDHash}
			locs[target] = append(locs[target], store.PostingLocation{File: p.File, Line: p.Line, Col: p.Col, EndCol: p.EndCol})
		}
		for target, l := range locs {
			u.postings[target] = append(u.postings[target], store.PostingRecord{SrcPkgHash: pkgHash, Locations: l})
		}
		for _, m := range entries.Methods {
			u.methods[m.Name] = append(u.methods[m.Name], m.Entry)
		}
		for _, s := range entries.SymStrs {
			u.symbols[s.IDHash] = append(u.symbols[s.IDHash], s.SymbolID)
		}
		for _, n := range entries.Names {
			name := strings.ToLower(n.Name)
			u.names[name] = append(u.names[name], n.IDHash)
		}
	}
	return u
}

func (u *Unsaved) unit(pkgHash uint64) (store.UnitBlob, bool) {
	if u == nil {
		return store.UnitBlob{}, false
	}
	unit, ok := u.units[pkgHash]
	return unit, ok
}

type unsavedKey struct{}

// WithUnsaved returns ctx in which queries read what current returns ahead of
// the index. current is called once, when a query first reads the index, and
// may return nil.
func WithUnsaved(ctx context.Context, current func() *Unsaved) context.Context {
	return context.WithValue(ctx, unsavedKey{}, sync.OnceValue(current))
}

func unsavedFrom(ctx context.Context) *Unsaved {
	current, ok := ctx.Value(unsavedKey{}).(func() *Unsaved)
	if !ok {
		return nil
	}
	return current()
}

// errUnsaved reports that types were asked of a package held only as facts.
var errUnsaved = errors.New("xref: unsaved content has no export data")

// postingRecords is store.DB.PostingsFor as of ctx.
func (r *Resolver) postingRecords(ctx context.Context, pkgHash, idHash uint64) ([]store.PostingRecord, error) {
	recs, err := r.db.PostingsFor(ctx, pkgHash, idHash)
	u := unsavedFrom(ctx)
	if err != nil || u == nil {
		return recs, err
	}
	recs = slices.DeleteFunc(recs, func(rec store.PostingRecord) bool {
		_, replaced := u.units[rec.SrcPkgHash]
		return replaced
	})
	return append(recs, u.postings[[2]uint64{pkgHash, idHash}]...), nil
}

// symbolIDStrings is store.DB.SymbolIDStrings as of ctx.
func (r *Resolver) symbolIDStrings(ctx context.Context, idHash uint64) ([]string, error) {
	ids, err := r.db.SymbolIDStrings(ctx, idHash)
	u := unsavedFrom(ctx)
	if err != nil || u == nil {
		return ids, err
	}
	for _, id := range u.symbols[idHash] {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// lookupMethod is store.DB.LookupMethod as of ctx.
func (r *Resolver) lookupMethod(ctx context.Context, name string) ([]store.MethodEntry, error) {
	entries, err := r.db.LookupMethod(ctx, name)
	u := unsavedFrom(ctx)
	if err != nil || u == nil {
		return entries, err
	}
	entries = slices.DeleteFunc(entries, func(e store.MethodEntry) bool {
		_, replaced := u.units[e.PkgHash]
		return replaced
	})
	return append(entries, u.methods[name]...), nil
}

// lookupNames is store.DB.LookupNamePrefix as of ctx. A name the unsaved
// content no longer declares is still listed, and resolves to nothing.
func (r *Resolver) lookupNames(ctx context.Context, prefix string) (map[string][]uint64, error) {
	found, err := r.db.LookupNamePrefix(ctx, prefix)
	u := unsavedFrom(ctx)
	if err != nil || u == nil {
		return found, err
	}
	lower := strings.ToLower(prefix)
	for name, ids := range u.names {
		if !strings.HasPrefix(name, lower) {
			continue
		}
		for _, id := range ids {
			if !slices.Contains(found[name], id) {
				found[name] = append(found[name], id)
			}
		}
	}
	return found, nil
}
