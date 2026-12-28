package index

import (
	"context"
	"maps"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// refKey identifies one reference by its target and location, comparable
// across a unit's facts-blob-decoded [store.Ref] and a
// [store.DB.PostingsFor]-decoded [store.PostingLocation]/[store.PostingRecord]
// pair.
type refKey struct {
	toPkgHash, toIDHash uint64
	file                string
	line, col, endCol   uint32
}

// factsRefs decodes every ref record in pkgPath's current facts blob into a
// refKey set.
func factsRefs(t *testing.T, db *store.DB, cas *store.CAS, pkgPath string) map[refKey]int {
	t.Helper()
	out := make(map[refKey]int)
	viewFacts(t, db, cas, pkgPath, func(v *store.View) {
		for i := 0; i < v.RefsCount(); i++ {
			r, err := v.RefAt(i)
			if err != nil {
				t.Fatalf("RefAt(%d): %v", i, err)
			}
			path, err := v.FileAt(int(r.FileIdx()))
			if err != nil {
				t.Fatalf("FileAt(%d): %v", r.FileIdx(), err)
			}
			out[refKey{r.ToPkgHash(), r.ToSymbolIDHash(), path, r.Line(), r.Col(), r.EndCol()}]++
		}
	})
	return out
}

// postingsRefsFrom decodes db's postings index entries contributed by
// srcPkgHash into the same refKey shape as factsRefs, scanning every
// (toPkgHash, toIDHash) pair actually present in wantTargets (facts alone
// does not expose "every target ever posted", so the test drives this from
// factsRefs' own keys instead of a separate posting-bucket enumeration).
func postingsRefsFrom(t *testing.T, db *store.DB, srcPkgHash uint64, wantTargets map[refKey]int) map[refKey]int {
	t.Helper()
	seenTargets := make(map[[2]uint64]bool)
	out := make(map[refKey]int)
	for k := range wantTargets {
		target := [2]uint64{k.toPkgHash, k.toIDHash}
		if seenTargets[target] {
			continue
		}
		seenTargets[target] = true

		recs, err := db.PostingsFor(context.Background(), k.toPkgHash, k.toIDHash)
		if err != nil {
			t.Fatalf("PostingsFor(%d, %d): %v", k.toPkgHash, k.toIDHash, err)
		}
		for _, rec := range recs {
			if rec.SrcPkgHash != srcPkgHash {
				continue
			}
			for _, loc := range rec.Locations {
				out[refKey{k.toPkgHash, k.toIDHash, loc.File, loc.Line, loc.Col, loc.EndCol}]++
			}
		}
	}
	return out
}

func TestBuild_Postings(t *testing.T) {
	snap := loadTestSnapshot(t)
	db, cas := openTestDB(t), openTestCAS(t)
	stats, err := Build(t.Context(), snap, db, cas, &Options{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Errors != 0 {
		t.Fatalf("Errors = %d, want 0", stats.Errors)
	}

	t.Run("match facts including duplicate counts", func(t *testing.T) {
		for _, path := range []string{pkgLeaf, pkgMid, pkgTop} {
			facts := factsRefs(t, db, cas, path)
			postings := postingsRefsFrom(t, db, store.Hash(path), facts)
			if !maps.Equal(facts, postings) {
				t.Errorf("%s: facts = %+v, postings = %+v", path, facts, postings)
			}
		}
	})

	helloID := findSymbolByName(t, db, cas, pkgLeaf, "Hello")
	t.Run("fresh database reuses cached postings", func(t *testing.T) {
		fresh := openTestDB(t)
		stats, err := Build(t.Context(), snap, fresh, cas, &Options{})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TypeChecked != 0 {
			t.Fatalf("warm CAS: TypeChecked = %d, want 0", stats.TypeChecked)
		}
		recs, err := fresh.PostingsFor(t.Context(), store.Hash(pkgLeaf), helloID)
		if err != nil {
			t.Fatal(err)
		}
		if !hasSrc(recs, store.Hash(pkgTop)) || !hasSrc(recs, store.Hash(pkgMid)) {
			t.Errorf("PostingsFor(leaf.Hello) = %+v, want entries from both top and mid", recs)
		}
	})

	t.Run("reindex removes stale references", func(t *testing.T) {
		ctx := t.Context()
		before, err := db.PostingsFor(ctx, store.Hash(pkgLeaf), helloID)
		if err != nil {
			t.Fatal(err)
		}
		if !hasSrc(before, store.Hash(pkgMid)) {
			t.Fatalf("PostingsFor(leaf.Hello) before reindex = %+v, want an entry from mid", before)
		}

		edited := []byte(`package mid

import "strings"

func Shout(name string) string {
	return strings.ToUpper("hello " + name)
}
`)
		reader := overlayReader(t, midSrcPath, edited)
		if _, err := ReindexPackages(ctx, snap, db, cas, []string{pkgMid}, reader, &Options{}); err != nil {
			t.Fatal(err)
		}
		after, err := db.PostingsFor(ctx, store.Hash(pkgLeaf), helloID)
		if err != nil {
			t.Fatal(err)
		}
		if hasSrc(after, store.Hash(pkgMid)) {
			t.Errorf("PostingsFor(leaf.Hello) after reindex = %+v, want mid's stale posting gone", after)
		}
	})
}

func hasSrc(recs []store.PostingRecord, srcPkgHash uint64) bool {
	for _, r := range recs {
		if r.SrcPkgHash == srcPkgHash {
			return true
		}
	}
	return false
}
