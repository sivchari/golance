package xref

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/sivchari/golance/internal/store"
)

// Unsaved is the facts of the packages holding content the index has not
// recorded. Queries under WithUnsaved read them in place of what the index has
// of those packages, and have built only those of the packages they read.
type Unsaved struct {
	replaced map[uint64]bool // by package hash
	build    func(pkgHashes []uint64) []*UnsavedUnit
	every    func() ([]uint64, []*UnsavedUnit)
	renamed  map[string]string // see index.Unsaved
}

// UnsavedUnit is the facts of one package, indexed the way the index indexes
// what it records.
type UnsavedUnit struct {
	blob     store.UnitBlob
	postings map[[2]uint64][]store.PostingLocation // by target
	methods  map[string][]store.MethodEntry
	symbols  map[uint64][]string
}

// NewUnsavedUnit indexes blob, facts without export data as [index.Unsaved]
// returns them.
func NewUnsavedUnit(blob *store.UnitBlob) *UnsavedUnit {
	u := &UnsavedUnit{
		blob:     *blob,
		postings: make(map[[2]uint64][]store.PostingLocation),
		methods:  make(map[string][]store.MethodEntry),
		symbols:  make(map[uint64][]string),
	}
	for _, p := range blob.Index.Postings {
		target := [2]uint64{p.TargetPkgHash, p.TargetIDHash}
		u.postings[target] = append(u.postings[target], store.PostingLocation{File: p.File, Line: p.Line, Col: p.Col, EndCol: p.EndCol})
	}
	for _, m := range blob.Index.Methods {
		u.methods[m.Name] = append(u.methods[m.Name], m.Entry)
	}
	for _, s := range blob.Index.SymStrs {
		u.symbols[s.IDHash] = append(u.symbols[s.IDHash], s.SymbolID)
	}
	return u
}

// NewUnsaved returns the facts of the packages hashed in pkgHashes. build
// returns those of some of them, in order and none nil; it is called for what a
// query reads, more than once for the same package. renamed holds the
// SymbolIDs the facts write in place of others.
func NewUnsaved(pkgHashes []uint64, build func(pkgHashes []uint64) []*UnsavedUnit, renamed map[string]string) *Unsaved {
	replaced := make(map[uint64]bool, len(pkgHashes))
	for _, hash := range pkgHashes {
		replaced[hash] = true
	}
	return &Unsaved{
		replaced: replaced,
		build:    build,
		every:    sync.OnceValues(func() ([]uint64, []*UnsavedUnit) { return pkgHashes, build(pkgHashes) }),
		renamed:  renamed,
	}
}

func (u *Unsaved) unit(pkgHash uint64) (store.UnitBlob, bool) {
	if u == nil || !u.replaced[pkgHash] {
		return store.UnitBlob{}, false
	}
	return u.build([]uint64{pkgHash})[0].blob, true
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
	recs = slices.DeleteFunc(recs, func(rec store.PostingRecord) bool { return u.replaced[rec.SrcPkgHash] })
	hashes, units := u.every()
	for i, unit := range units {
		if locs := unit.postings[[2]uint64{pkgHash, idHash}]; len(locs) > 0 {
			recs = append(recs, store.PostingRecord{SrcPkgHash: hashes[i], Locations: locs})
		}
	}
	return recs, nil
}

// symbolIDStrings is store.DB.SymbolIDStrings as of ctx.
func (r *Resolver) symbolIDStrings(ctx context.Context, idHash uint64) ([]string, error) {
	ids, err := r.db.SymbolIDStrings(ctx, idHash)
	u := unsavedFrom(ctx)
	if err != nil || u == nil {
		return ids, err
	}
	_, units := u.every()
	for _, unit := range units {
		for _, id := range unit.symbols[idHash] {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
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
	entries = slices.DeleteFunc(entries, func(e store.MethodEntry) bool { return u.replaced[e.PkgHash] })
	_, units := u.every()
	for _, unit := range units {
		entries = append(entries, unit.methods[name]...)
	}
	return entries, nil
}
