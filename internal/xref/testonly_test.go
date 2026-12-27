package xref

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// writeFixture writes files (slash-separated path relative to the root) into
// a fresh directory and returns its symlink-resolved path, the form
// go/packages reports file names in.
func writeFixture(tb testing.TB, files map[string]string) string {
	tb.Helper()
	root, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatalf("eval temp dir: %v", err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			tb.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			tb.Fatalf("write %s: %v", name, err)
		}
	}
	return root
}

// locationStrings renders locs as sorted "rel/path:line" strings.
func locationStrings(root string, locs []Location) []string {
	out := make([]string, 0, len(locs))
	for _, l := range locs {
		rel, err := filepath.Rel(root, l.File)
		if err != nil || strings.HasPrefix(rel, "..") {
			rel = filepath.Base(filepath.Dir(l.File)) + "/" + filepath.Base(l.File)
		}
		out = append(out, filepath.ToSlash(rel)+":"+strconv.Itoa(int(l.Line)))
	}
	sort.Strings(out)
	return out
}

var testOnlyFixture = map[string]string{
	"go.mod": "module example.com/fx\n\ngo 1.23\n",
	"lib/lib.go": `package lib

type Doer interface{ Do() }

func Do() {}
`,
	"inonly/a_test.go": `package inonly

import (
	"testing"

	"example.com/fx/lib"
)

type fake struct{}

func (fake) Do() {}

var _ lib.Doer = fake{}

func TestA(t *testing.T) { lib.Do() }
`,
	"extonly/a_test.go": `package extonly_test

import (
	"testing"

	"example.com/fx/lib"
)

func TestA(t *testing.T) { lib.Do() }
`,
	"both/a_test.go": `package both

import "testing"

func Helper() {}

func TestA(t *testing.T) { Helper() }
`,
	"both/b_test.go": `package both_test

import (
	"testing"

	"example.com/fx/both"
)

func TestB(t *testing.T) { both.Helper() }
`,
}

func TestReferences_TestOnlyDirectories(t *testing.T) {
	root := writeFixture(t, testOnlyFixture)
	r, _ := newResolverForDir(t, root)
	lib := filepath.Join(root, "lib", "lib.go")
	// The first "Do" identifier is the interface method; take func Do.
	positions := identOccurrences(t, lib, "Do")
	line, col := positions[len(positions)-1].Line, positions[len(positions)-1].Column

	locs, err := r.References(context.Background(), lib, line, col, true)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	want := []string{"extonly/a_test.go:9", "inonly/a_test.go:15", "lib/lib.go:5"}
	assertStrings(t, locationStrings(root, locs), want)

	helper := filepath.Join(root, "both", "a_test.go")
	line, col = identOccurrence(t, helper, "Helper")
	locs, err = r.References(context.Background(), helper, line, col, true)
	if err != nil {
		t.Fatalf("References(Helper): %v", err)
	}
	want = []string{"both/a_test.go:5", "both/a_test.go:7", "both/b_test.go:9"}
	assertStrings(t, locationStrings(root, locs), want)
}

func TestImplementation_TestOnlyDirectory(t *testing.T) {
	root := writeFixture(t, testOnlyFixture)
	r, _ := newResolverForDir(t, root)
	lib := filepath.Join(root, "lib", "lib.go")
	line, col := identOccurrence(t, lib, "Doer")

	locs, err := r.Implementation(context.Background(), lib, line, col)
	if err != nil {
		t.Fatalf("Implementation: %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"inonly/a_test.go:9"})

	infos, err := r.WorkspaceSymbol(context.Background(), "fake")
	if err != nil {
		t.Fatalf("WorkspaceSymbol: %v", err)
	}
	if len(infos) != 1 || infos[0].Container != "example.com/fx/inonly" {
		t.Errorf("WorkspaceSymbol(fake) = %+v, want the type in inonly", infos)
	}
}

func assertStrings(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestReferences_BuildConstrainedTestFilesAreLeftOut(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod":            "module example.com/bc\n\ngo 1.23\n",
		"p/p.go":            "package p\n\nfunc Use() string { return \"\" }\n",
		"p/a_test.go":       "package p\n\nimport \"testing\"\n\nfunc helper() {}\n\nfunc TestA(t *testing.T) { helper(); Use() }\n",
		"p/a_plan9_test.go": "package p\n\nfunc helper() { Use() }\n",
	})
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	stats, err := index.Build(context.Background(), snap, db, cas, &index.Options{})
	if err != nil || stats.Errors != 0 {
		t.Fatalf("index.Build: %v, %d errors", err, stats.Errors)
	}
	if stats.Incomplete != 0 {
		t.Errorf("Stats.Incomplete = %d, want 0: an excluded file must not be type-checked with its package", stats.Incomplete)
	}

	file := filepath.Join(root, "p", "p.go")
	line, col := identOccurrence(t, file, "Use")
	locs, err := New(db, cas, snap, false).References(context.Background(), file, line, col, true)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"p/a_test.go:7", "p/p.go:3"})
}
