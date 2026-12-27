package langfeat

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"testing"
	"weak"
)

func parseForCounts(t *testing.T, src string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "a.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// TestUsageCache_KeepsPackagesInUse asserts that the counts of a package are
// still kept after completing in several others, as when moving about a
// repository, so that its files are not walked again.
func TestUsageCache_KeepsPackagesInUse(t *testing.T) {
	const packages = 10
	var cache UsageCache
	current := make([]*ast.File, packages)
	other := make([]*ast.File, packages)
	for i := range packages {
		current[i] = parseForCounts(t, "package a\n")
		other[i] = parseForCounts(t, "package a\n\nvar x = y\n")
	}
	ask := func(i int) *nameCounts {
		total, _ := cache.counts(fmt.Sprint("p", i), current[i], []*ast.File{current[i], other[i]})
		return total
	}

	var first [packages]*nameCounts
	for i := range packages {
		first[i] = ask(i)
	}
	for i := range packages {
		if ask(i) != first[i] {
			t.Errorf("package %d was counted again", i)
		}
	}
}

// TestUsageCache_DoesNotKeepFiles asserts that what is kept of a package does
// not keep its syntax trees alive once the checker has let go of them.
func TestUsageCache_DoesNotKeepFiles(t *testing.T) {
	var cache UsageCache
	kept := func() [2]weak.Pointer[ast.File] {
		current := parseForCounts(t, "package a\n")
		other := parseForCounts(t, "package a\n\nvar x = y\n")
		cache.counts("a", current, []*ast.File{current, other})
		return [2]weak.Pointer[ast.File]{weak.Make(current), weak.Make(other)}
	}()
	runtime.GC()
	for i, f := range kept {
		if f.Value() != nil {
			t.Errorf("file %d is still held", i)
		}
	}
	runtime.KeepAlive(&cache)
}
