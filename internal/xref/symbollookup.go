package xref

import (
	"context"

	"github.com/sivchari/golance/internal/store"
)

// TypeDeclaration returns the declaration location of the object identified
// by (pkgPath, objPath) — an objectpath.Path string computed the same way
// internal/index's facts extraction computes it (see store.BuildSymbolID)
// — for resolving textDocument/typeDefinition when the type lives in a
// different package than the query (see internal/langfeat.TypeDefinitions).
// ok is false if pkgPath's facts are not indexed, no symbol in them
// matches, or ctx is canceled.
func (r *Resolver) TypeDeclaration(ctx context.Context, pkgPath, objPath string) (Location, bool) {
	id := store.BuildSymbolID(pkgPath, objPath)
	// The caller's types may be of unsaved content, whose facts write some
	// IDs as others.
	if u := unsavedFrom(ctx); u != nil {
		if renamed, ok := u.renamed[id]; ok {
			id = renamed
		}
	}
	idHash := store.Hash(id)
	_, _, loc, err := r.symbolByHash(ctx, store.Hash(pkgPath), idHash)
	return loc, err == nil
}

// SymbolDoc returns the doc comment recorded for the object identified by
// (pkgPath, objPath), for resolving completionItem/resolve when the
// candidate is declared in a different package than the query (see
// internal/langfeat.ResolveCompletionDoc). ok is false under the same
// conditions as TypeDeclaration.
func (r *Resolver) SymbolDoc(ctx context.Context, pkgPath, objPath string) (string, bool) {
	u, err := r.unitBlob(ctx, store.Hash(pkgPath))
	if err != nil {
		return "", false
	}
	v, err := store.NewView(u.Facts)
	if err != nil {
		return "", false
	}
	s, ok := v.LookupSymbol(store.Hash(store.BuildSymbolID(pkgPath, objPath)))
	if !ok {
		return "", false
	}
	return s.Doc(), true
}
