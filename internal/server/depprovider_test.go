package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// The dependency providers and their cache live as long as the dependency set:
// an edit of a root package keeps them, so that the next query does not check
// the import closure again, and a new dependency replaces them.
func TestEnsureDepProvider_ReusedWhileDepsAreUnchanged(t *testing.T) {
	root := &graph.Package{ImportPath: "example.com/root", Root: true, Dir: "/root"}
	edited := &graph.Package{ImportPath: "example.com/root", Root: true, Dir: "/root", GoFiles: []string{"edited.go"}}
	fmtPkg := &graph.Package{ImportPath: "fmt", Dir: "/goroot/src/fmt", GoFiles: []string{"print.go"}}
	stringsPkg := &graph.Package{ImportPath: "strings", Dir: "/goroot/src/strings", GoFiles: []string{"strings.go"}}

	for _, tt := range []struct {
		name       string
		next       []*graph.Package
		wantReused bool
	}{
		{"a root package was edited", []*graph.Package{edited, fmtPkg}, true},
		{"a dependency was added", []*graph.Package{root, fmtPkg, stringsPkg}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := func(pkgs ...*graph.Package) *graph.Snapshot {
				snap := &graph.Snapshot{Packages: map[string]*graph.Package{}}
				for _, p := range pkgs {
					snap.Packages[p.ImportPath] = p
				}
				return snap
			}
			s := &Server{connection: &connection{}}
			before, after := snapshot(root, fmtPkg), snapshot(tt.next...)
			first := s.ensureDepProvider(nil, before)
			if first.depProvider == nil || first.depExportProvider == nil || first.depProvider == first.depExportProvider {
				t.Fatal("want distinct navigation and export providers")
			}
			if first.depExports == nil || first.depMethodSets == nil {
				t.Fatal("want an export cache and a method index")
			}
			old := &workspace{snap: before, dependencyProviders: first}
			next := s.ensureDepProvider(old, after)
			if next.depSource.snap.Load() != after || !tt.wantReused && old.depSource.snap.Load() != before {
				t.Fatal("dependency provider points to the wrong graph")
			}
			for what, reused := range map[string]bool{
				"navigation provider": next.depProvider == first.depProvider,
				"export provider":     next.depExportProvider == first.depExportProvider,
				"cache":               next.depExports == first.depExports,
				"method sets":         next.depMethodSets == first.depMethodSets,
			} {
				if reused != tt.wantReused {
					t.Errorf("%s reused = %v, want %v", what, reused, tt.wantReused)
				}
			}
		})
	}
}

// TestSetWorkspace_DepProviderCacheSurvivesReload is the end-to-end version
// of TestEnsureDepProvider_ReusedWhenDepsUnchanged, against a real
// setWorkspace call and a real depcheck.Provider check: priming the
// Provider's cache for "strings" via one setWorkspace-installed workspace,
// then calling setWorkspace again with a freshly (but identically) loaded
// snapshot must leave that cache warm — a second Package("strings") call
// must be served from the LRU (Checked() unchanged), not re-check it cold.
func TestSetWorkspace_DepProviderCacheSurvivesReload(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap1, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load (first): %v", err)
	}

	s := newWorkspaceOnlyServerAt(t, root, snap1)

	ctx := context.Background()
	if _, err := s.workspace().depProvider.Package(ctx, "strings"); err != nil {
		t.Fatalf("Package(strings) on the first workspace: %v", err)
	}
	checkedBefore := s.workspace().depProvider.Checked()
	if checkedBefore == 0 {
		t.Fatal("Checked() == 0 after a cold Package call; test setup is wrong")
	}
	providerBefore := s.workspace().depProvider

	// Simulate a reload triggered by an ordinary edit (e.g. a new file
	// landing in an already-known package directory — see
	// needsGraphReload): a fresh graph.Load of the SAME module, producing a
	// distinct *graph.Snapshot with the identical dependency set.
	snap2, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load (second): %v", err)
	}
	if snap1 == snap2 {
		t.Fatal("graph.Load returned the same *graph.Snapshot twice; test setup is wrong")
	}
	s.setWorkspace(root, snap2)

	if s.workspace().depProvider != providerBefore {
		t.Fatal("setWorkspace rebuilt depProvider across a reload with an unchanged dependency set")
	}
	if _, err := s.workspace().depProvider.Package(ctx, "strings"); err != nil {
		t.Fatalf("Package(strings) on the second workspace: %v", err)
	}
	if got := s.workspace().depProvider.Checked(); got != checkedBefore {
		t.Errorf("Checked() = %d after the reload, want unchanged %d (a warm cache hit, not a cold re-check)", got, checkedBefore)
	}
}
