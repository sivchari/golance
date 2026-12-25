package index

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
)

// The index judges a closed file as the check engine judges an open one.
func TestBuild_SizesFollowTheArch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/sized\n\ngo 1.26\n")
	writeFile(t, dir, "a.go", "package sized\n\nconst Big int = 1 << 40\n")
	writeFile(t, dir, "a_test.go", "package sized\n")
	snap, err := graph.Load(graph.Options{Dir: dir, Env: map[string]string{"GOARCH": "386"}}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}

	db := openTestDB(t)

	stats, err := Build(context.Background(), snap, db, openTestCAS(t), &Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.Incomplete != 1 {
		t.Errorf("Incomplete = %d, want 1: 1 << 40 overflows int on 386", stats.Incomplete)
	}
	// What is published for the closed file.
	reports, err := Reports(db, dir, false)
	if err != nil {
		t.Fatalf("Reports: %v", err)
	}
	overflows := func(d check.Diag) bool { return strings.Contains(d.Message, "overflows") }
	if !slices.ContainsFunc(reports, func(r Report) bool { return slices.ContainsFunc(r.Diagnostics, overflows) }) {
		t.Errorf("reports = %+v, want 1 << 40 reported to overflow", reports)
	}
}
