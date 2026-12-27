package server

import (
	"fmt"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// cycleSnapshot returns a graph of the given packages, each with its imports.
func cycleSnapshot(imports, testImports map[string][]string) *graph.Snapshot {
	pkgs := make(map[string]*graph.Package, len(imports))
	for path, deps := range imports {
		pkgs[path] = &graph.Package{ImportPath: path, GoFiles: []string{path + ".go"}, Imports: deps, TestImports: testImports[path]}
	}
	return (&graph.Snapshot{Packages: map[string]*graph.Package{}}).With(pkgs)
}

func TestCycleFinderChain_FollowsProductionImportsOnly(t *testing.T) {
	snap := cycleSnapshot(map[string][]string{
		"leaf":   nil,
		"mid":    {"other", "leaf"},
		"top":    {"mid"},
		"other":  nil,
		"tested": nil,
	}, map[string][]string{"tested": {"leaf"}})
	f := newCycleFinder(snap, "leaf")

	for _, tc := range []struct {
		to   string
		want []string
	}{
		{to: "top", want: []string{"leaf", "mid", "top"}},
		{to: "mid", want: []string{"leaf", "mid"}},
		{to: "other"},
		// Only the tests of "tested" import "leaf", so importing it closes
		// no cycle.
		{to: "tested"},
		{to: "unknown"},
	} {
		if got := f.chain(tc.to); !slices.Equal(got, tc.want) {
			t.Errorf("chain(%q) = %q, want %q", tc.to, got, tc.want)
		}
	}
}

// BenchmarkCycleFinder_Imports is what a check of a command's package pays:
// nothing imports it, and what it imports depends on much.
func BenchmarkCycleFinder_Imports(b *testing.B) {
	const n = 2000
	imports := map[string][]string{"main": nil}
	for i := range n {
		var deps []string
		for j := i + 1; j < n && j <= i+20; j++ {
			deps = append(deps, fmt.Sprint("p", j))
		}
		imports[fmt.Sprint("p", i)] = deps
	}
	snap := cycleSnapshot(imports, nil)
	b.ReportAllocs()
	for b.Loop() {
		f := newCycleFinder(snap, "main")
		for i := range 50 {
			if chain := f.chain(fmt.Sprint("p", i)); chain != nil {
				b.Fatalf("chain = %q", chain)
			}
		}
	}
}
