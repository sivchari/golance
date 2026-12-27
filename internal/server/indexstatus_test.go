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
func TestIndexStatus_Observe(t *testing.T) {
	var p indexStatus
	upTo := p.latest()
	p.observe("a", 1)
	if !p.stale().has("a") {
		t.Fatal("stale() lacks a after observe")
	}
	p.read(upTo, []string{"a"})
	if p.stale() != nil {
		t.Error("a is pending after a read of it")
	}

	p.observe("a", 2)
	p.settle(upTo, nil)
	if p.stale() != nil {
		t.Error("a is pending after a comparison that did not find it stale")
	}

	p.mark("a")
	p.observe("a", 3)
	p.read(upTo, []string{"a"})
	if !p.stale().has("a") {
		t.Error("a is not pending although the read began before the event")
	}
}

// A package stays pending until what was read covers the last event naming it,
// and the set stays the same one while its packages do.
func TestIndexStatus_MarkDoneSettle(t *testing.T) {
	var p indexStatus
	holds := func(want ...string) {
		t.Helper()
		set := p.stale()
		if (set == nil) != (len(want) == 0) {
			t.Errorf("stale() = %v, want %v", set, want)
			return
		}
		for _, path := range []string{"a", "b", "c"} {
			if got := set.has(path); got != slices.Contains(want, path) {
				t.Errorf("stale().has(%s) = %v, want %v", path, got, !got)
			}
		}
	}

	holds()
	p.mark("a", "b")
	holds("a", "b")
	before := p.stale()
	p.mark("a")
	if p.stale() != before {
		t.Error("stale() is another set after marking what is in it")
	}

	upTo := p.latest()
	p.mark("b")
	p.read(upTo, []string{"a", "b"})
	holds("b")

	p.settle(p.latest(), []string{"c"})
	holds("c")

	upTo = p.latest()
	p.mark("a")
	p.settle(upTo, nil)
	holds("a")

	p.read(p.latest(), []string{"a"})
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
		return s.status.stale() == nil && exportUnchanged(t.Context(), ws, idx, staleA, RelativeIndexPaths(root))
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
			s.status.mark(staleA)

			tt.read(t, s, root)

			if s.lacking(needCurrent, new(arrival)) != nil {
				t.Error("a query still waits for a")
			}
			if !s.status.stale().has(staleA) {
				t.Error("a is no longer pending")
			}
		})
	}
}

// A query waits for what had changed when it found the index: not for what
// changed later, nor for what no read is coming for, nor without an index to
// come.
func TestServer_Lacking(t *testing.T) {
	s := &Server{}
	s.ws.Store(&workspace{})
	s.idx.Store(&indexState{})
	s.status.mark("a")
	var at arrival
	waits := func(want bool, when string) {
		t.Helper()
		if got := s.lacking(needCurrent, &at) != nil; got != want {
			t.Errorf("%s: a query waits = %v, want %v", when, got, want)
		}
	}

	waits(true, "with a package to read")
	s.status.mark("b")
	s.status.read(at.seq, []string{"a"})
	waits(false, "with only a later change to read")

	at = arrival{}
	waits(true, "arriving after that change")
	s.status.fail(s.status.latest(), everyPackage)
	waits(false, "with no read coming")

	s.status.enter(indexBuilding)
	waits(true, "with an index being built")
	s.idx.Store(nil)
	s.status.enter(indexNone)
	waits(false, "with no index coming")
}
