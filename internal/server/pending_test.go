package server

import (
	"slices"
	"testing"
)

// A package stays pending until what was read covers the last event naming it,
// and the set stays the same one while its packages do.
func TestPendingPackages_MarkDoneSettle(t *testing.T) {
	var p pendingPackages
	holds := func(want ...string) {
		t.Helper()
		set := p.current()
		if (set == nil) != (len(want) == 0) {
			t.Errorf("current() = %v, want %v", set, want)
			return
		}
		for _, path := range []string{"a", "b", "c"} {
			if got := set.has(path); got != slices.Contains(want, path) {
				t.Errorf("current().has(%s) = %v, want %v", path, got, !got)
			}
		}
	}

	holds()
	p.mark("a", "b")
	holds("a", "b")
	before := p.current()
	p.mark("a")
	if p.current() != before {
		t.Error("current() is another set after marking what is in it")
	}

	upTo := p.latest()
	p.mark("b")
	p.done(upTo, []string{"a", "b"})
	holds("b")

	p.settle(p.latest(), []string{"c"})
	holds("c")

	upTo = p.latest()
	p.mark("a")
	p.settle(upTo, nil)
	holds("a")

	p.done(p.latest(), []string{"a"})
	holds()
}
