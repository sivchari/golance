package xref

import (
	"context"
	"go/types"
	"testing"
)

// TestImplementation_RepeatQueryReusesConfirmationAndUnits pins that a repeat
// query neither confirms candidates again nor reads any package's unit again.
func TestImplementation_RepeatQueryReusesConfirmationAndUnits(t *testing.T) {
	root := generateBenchModule(t, 40)
	r, snap := newBenchResolver(t, root)
	targetFile := benchTargetFile(t, snap)
	line, col := benchIdentPos(t, targetFile, "Iface")
	ctx := context.Background()

	first, err := r.Implementation(ctx, targetFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (first query): %v", err)
	}
	if len(first) == 0 {
		t.Fatal("Implementation (first query) returned no results")
	}
	runs := r.confirmRunCount()
	hits, misses := r.units.stats()
	if runs == 0 || hits == 0 || misses == 0 {
		t.Errorf("after the first query: %d confirmation runs, %d unit hits, %d misses, want all above 0", runs, hits, misses)
	}

	second, err := r.Implementation(ctx, targetFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (repeat query): %v", err)
	}
	if len(second) != len(first) {
		t.Errorf("repeat query returned %d results, want %d", len(second), len(first))
	}
	if got := r.confirmRunCount(); got != runs {
		t.Errorf("repeat query added %d confirmation runs, want 0", got-runs)
	}
	repeatHits, repeatMisses := r.units.stats()
	if repeatMisses != misses || repeatHits <= hits {
		t.Errorf("repeat query: unit hits %d -> %d, misses %d -> %d, want more hits and no more misses", hits, repeatHits, misses, repeatMisses)
	}
}

// TestReferences_InterfaceMethodRepeatQueryReusesConfirmation is the same for
// the confirmation References runs on an interface method, which answers from
// facts and so decodes no export data at all.
func TestReferences_InterfaceMethodRepeatQueryReusesConfirmation(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod":         "module example.com/memo\n\ngo 1.23\n",
		"iface/iface.go": "package iface\n\ntype Talker interface {\n\tSay() string\n}\n",
		"impl/impl.go":   "package impl\n\ntype Concrete struct{}\n\nfunc (Concrete) Say() string { return \"hi\" }\n\nfunc Call() string { return Concrete{}.Say() }\n",
	})
	r, _ := newResolverForDir(t, root)
	path, line, col := at(t, root, "iface/iface.go", "Say", 0)
	ctx := context.Background()

	first, err := r.References(ctx, path, line, col, false)
	if err != nil {
		t.Fatalf("References (first query): %v", err)
	}
	assertStrings(t, locationStrings(root, first), []string{"impl/impl.go:7"})
	runs := r.confirmRunCount()
	if runs == 0 {
		t.Error("confirmRunCount() after the first query = 0, want above 0")
	}

	second, err := r.References(ctx, path, line, col, false)
	if err != nil {
		t.Fatalf("References (repeat query): %v", err)
	}
	assertStrings(t, locationStrings(root, second), []string{"impl/impl.go:7"})
	if got := r.confirmRunCount(); got != runs {
		t.Errorf("repeat query added %d confirmation runs, want 0", got-runs)
	}
	if got := r.cache.Decodes(); got != 0 {
		t.Errorf("cache.Decodes() = %d, want 0", got)
	}
}

// TestResolver_Invalidate_ClearsConfirmMemo pins Invalidate's own memo
// clearing (see its doc for why a full clear rather than a surgical
// per-package drop): a query after Invalidate must re-run confirmation
// instead of silently reusing a candidate set computed before the
// invalidated packages' facts changed, and must still return correct
// results afterward.
func TestResolver_Invalidate_ClearsConfirmMemo(t *testing.T) {
	root := generateBenchModule(t, 12)
	r, snap := newBenchResolver(t, root)
	targetFile := benchTargetFile(t, snap)
	line, col := benchIdentPos(t, targetFile, "Iface")
	ctx := context.Background()

	first, err := r.Implementation(ctx, targetFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (before Invalidate): %v", err)
	}
	runsBeforeInvalidate := r.confirmRunCount()
	if runsBeforeInvalidate == 0 {
		t.Fatalf("confirmRunCount() before Invalidate = 0, want > 0")
	}

	r.Invalidate([]string{benchModuleName + "/target"})

	second, err := r.Implementation(ctx, targetFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (after Invalidate): %v", err)
	}
	runsAfterInvalidate := r.confirmRunCount()
	if runsAfterInvalidate <= runsBeforeInvalidate {
		t.Errorf("Invalidate did not force a re-run: confirmRunCount() stayed at %d, want > %d", runsAfterInvalidate, runsBeforeInvalidate)
	}
	if len(second) != len(first) {
		t.Errorf("Implementation after Invalidate returned %d results, want %d (same as before -- Invalidate must not change correctness, only freshness)", len(second), len(first))
	}
}

// TestImplementingTypes_MemoEvictsAtCap is implementingTypesMemo's own
// regression test, WithConfirmMemoCapacity's whole reason for existing: a
// cap small enough to cross within a handful of distinct interfaces forces
// confirmMemo's LRU eviction, so a later repeat query for an
// already-evicted interface is NOT free -- proving the cap actually bounds
// the memo's growth instead of being dead configuration.
func TestImplementingTypes_MemoEvictsAtCap(t *testing.T) {
	root, pkgPaths := writeMultiIfaceModule(t, 5)
	const tinyCap = 2
	r, _ := newBenchResolver(t, root, WithConfirmMemoCapacity(tinyCap))
	ctx := context.Background()

	ifaceOf := func(pkgPath string) (*types.Named, *types.Interface) {
		t.Helper()
		named, err := r.resolveNamed(ctx, pkgPath, "Iface")
		if err != nil {
			t.Fatalf("resolveNamed(%s): %v", pkgPath, err)
		}
		iface, ok := named.Underlying().(*types.Interface)
		if !ok {
			t.Fatalf("%s.Iface underlying is not an interface", pkgPath)
		}
		return named, iface
	}

	for _, p := range pkgPaths {
		named, iface := ifaceOf(p)
		if _, err := r.implementingTypes(ctx, named, iface, []string{"M"}, newImplDiag([]string{"M"})); err != nil {
			t.Fatalf("implementingTypes(%s) (first pass): %v", p, err)
		}
	}
	runsAfterFirst := r.confirmRunCount()
	if runsAfterFirst != int64(len(pkgPaths)) {
		t.Fatalf("confirmRunCount() after first pass = %d, want %d (one run per distinct interface)", runsAfterFirst, len(pkgPaths))
	}
	if got := r.implementingTypesMemo.len(); got != tinyCap {
		t.Fatalf("implementingTypesMemo.len() after first pass = %d, want %d (bounded by WithConfirmMemoCapacity)", got, tinyCap)
	}

	// pkgPaths[0] was the first inserted and so the first evicted under a
	// tinyCap LRU once later, distinct interfaces pushed it out; re-querying
	// it must re-run confirmation instead of hitting a stale memo slot.
	named, iface := ifaceOf(pkgPaths[0])
	if _, err := r.implementingTypes(ctx, named, iface, []string{"M"}, newImplDiag([]string{"M"})); err != nil {
		t.Fatalf("implementingTypes(%s) (repeat, after eviction): %v", pkgPaths[0], err)
	}
	runsAfterRepeat := r.confirmRunCount()
	if runsAfterRepeat != runsAfterFirst+1 {
		t.Errorf("repeat query for an evicted interface added %d confirmation runs, want exactly 1 (the cap should have evicted it)", runsAfterRepeat-runsAfterFirst)
	}
}
