package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// A record found out of date with no event saying so is pending until the next
// read of the package, even one begun before it was found, and an event's mark
// is not weakened by finding it.
func TestPendingPackages_Observe(t *testing.T) {
	var p pendingPackages
	upTo := p.latest()
	p.observe("a", 1)
	if !p.current().has("a") {
		t.Fatal("current() lacks a after observe")
	}
	p.done(upTo, []string{"a"})
	if p.current() != nil {
		t.Error("a is pending after a read of it")
	}

	p.observe("a", 2)
	p.settle(upTo, nil)
	if p.current() != nil {
		t.Error("a is pending after a comparison that did not find it stale")
	}

	p.mark("a")
	p.observe("a", 3)
	p.done(upTo, []string{"a"})
	if !p.current().has("a") {
		t.Error("a is not pending although the read began before the event")
	}
}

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

// A record found out of date with no event is read again: nothing else would,
// and a query waiting for the package would wait for ever.
func TestServer_OutOfDateRecord_IsReadAgain(t *testing.T) {
	s, root := newStaleServer(t)
	ws, idx := s.workspace(), s.idx.Load()
	writeTempFile(t, filepath.Join(root, "a"), "a.go", staleDeclEdit)

	if _, err := ws.engine.Get(t.Context(), filepath.Join(root, "c", "c.go")); err != nil {
		t.Fatalf("Get: %v", err)
	}
	waitFor(t, "a to be recorded again", func() bool {
		return s.pending.current() == nil && exportUnchanged(t.Context(), ws, idx, staleA, RelativeIndexPaths(root))
	})
}

// A package no read is coming for is not awaited, while its importers still
// take it from source.
func TestServer_UnreadablePackage_IsNotAwaited(t *testing.T) {
	tests := []struct {
		name string
		read func(t *testing.T, s *Server, root string)
	}{
		{"its reindex fails", func(t *testing.T, s *Server, root string) {
			t.Helper()
			if err := os.Remove(filepath.Join(root, "a", "a.go")); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			_ = s.reindexPackages(t.Context(), s.workspace(), s.idx.Load(), []string{staleA}, nil)
		}},
		{"the comparison with the files fails", func(t *testing.T, s *Server, _ string) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			s.staleIndexPackages(ctx)
		}},
		{"the graph cannot be loaded", func(t *testing.T, s *Server, root string) {
			t.Helper()
			writeTempFile(t, root, "go.mod", "not a go.mod\n")
			s.revalidateGraph(graph.Options{Dir: root}, []string{allPackagesPattern})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newStaleServer(t)
			s.pending.mark(staleA)

			tt.read(t, s, root)

			if n := s.pending.awaited(s.pending.latest()); n != 0 {
				t.Errorf("awaited() = %d, want 0", n)
			}
			if !s.pending.current().has(staleA) {
				t.Error("a is no longer pending")
			}
		})
	}
}
