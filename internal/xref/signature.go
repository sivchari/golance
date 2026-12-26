package xref

import (
	"context"
	"go/types"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/sigmatch"
)

// liveFingerprint fingerprints sig, a signature the facts may not record,
// keeping its text for [Resolver.sameSignature].
func (r *Resolver) liveFingerprint(sig *types.Signature) uint64 {
	text := index.CanonicalSignature(sig)
	fp := sigmatch.Fingerprint(text)
	r.liveSignatures.Store(fp, text)
	return fp
}

// signatureText returns the canonical text of the signature fingerprinted
// fp, "" if neither the facts nor this Resolver has it.
func (r *Resolver) signatureText(ctx context.Context, fp uint64) (string, error) {
	if text, ok := r.liveSignatures.Load(fp); ok {
		if s, ok := text.(string); ok {
			return s, nil
		}
	}
	texts, err := r.db.SymbolIDStrings(ctx, fp)
	if err != nil || len(texts) == 0 {
		return "", err
	}
	return texts[0], nil
}

// sameSignature reports whether the signatures fingerprinted a and b may be
// identical: they are the same, or one mentions type parameters some
// instantiation of which makes them so.
func (r *Resolver) sameSignature(ctx context.Context, a, b uint64) (bool, error) {
	if a == b {
		return true, nil
	}
	if !sigmatch.Generic(a) && !sigmatch.Generic(b) {
		return false, nil
	}
	x, err := r.signatureText(ctx, a)
	if err != nil || x == "" {
		return false, err
	}
	y, err := r.signatureText(ctx, b)
	if err != nil || y == "" {
		return false, err
	}
	return sigmatch.Unify(x, y), nil
}
