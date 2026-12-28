package index

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// unitFiles returns the base names of the files in pkgPath's facts unit.
func unitFiles(t *testing.T, db *store.DB, cas *store.CAS, pkgPath string) []string {
	t.Helper()
	var names []string
	viewFacts(t, db, cas, pkgPath, func(v *store.View) {
		for i := range v.FileCount() {
			f, err := v.FileAt(i)
			if err != nil {
				t.Fatalf("FileAt(%d): %v", i, err)
			}
			names = append(names, filepath.Base(f))
		}
	})
	slices.Sort(names)
	return names
}

func TestBuild_ExternalTestPackage(t *testing.T) {
	const fooSrc = `package foo

func Symbol() int { return 42 }
`
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/exttestmod\n\ngo 1.23\n")
	writeFile(t, dir, "foo/foo.go", fooSrc)
	writeFile(t, dir, "foo/foo_test.go", `package foo

import "testing"

func TestInPackage(t *testing.T) {
	if Symbol() != 42 {
		t.Fatal("Symbol() != 42")
	}
}
`)
	writeFile(t, dir, "foo/foo_ext_test.go", `package foo_test

import (
	"testing"

	"example.com/exttestmod/foo"
)

func TestExternal(t *testing.T) {
	if foo.Symbol() != 42 {
		t.Fatal("foo.Symbol() != 42")
	}
}
`)

	const pkgFoo = "example.com/exttestmod/foo"
	snap := loadSnapshot(t, dir)
	var pkgFooTest string
	for path, pkg := range snap.Packages {
		if snap.IsExternalTestOfRoot(pkg) && pkg.ForTest == pkgFoo {
			pkgFooTest = path
			break
		}
	}
	if pkgFooTest == "" {
		t.Fatalf("no external test package of %s found in snapshot", pkgFoo)
	}

	db, cas := openTestDB(t), openTestCAS(t)
	stats, err := Build(t.Context(), snap, db, cas, &Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("Build: %d errors", stats.Errors)
	}
	if stats.Processed != 2 {
		t.Errorf("Processed = %d, want 2 (foo, foo_test)", stats.Processed)
	}

	for pkgPath, want := range map[string][]string{
		pkgFooTest: {"foo_ext_test.go"},
		pkgFoo:     {"foo.go", "foo_test.go"},
	} {
		if got := unitFiles(t, db, cas, pkgPath); !slices.Equal(got, want) {
			t.Errorf("files of %s = %v, want %v", pkgPath, got, want)
		}
	}

	// References and rename find the use in the external test file through
	// this posting.
	symbol := findSymbolByName(t, db, cas, pkgFoo, "Symbol")
	recs := postingsFor(t, db, store.Hash(pkgFoo), symbol)
	i := slices.IndexFunc(recs, func(r store.PostingRecord) bool { return r.SrcPkgHash == store.Hash(pkgFooTest) })
	if i < 0 || len(recs[i].Locations) != 1 {
		t.Errorf("postings of foo.Symbol = %+v, want one location from %s", recs, pkgFooTest)
	}

	// Changing the base package's API must refresh the external test too.
	writeFile(t, dir, "foo/foo.go", fooSrc+"\nfunc Extra() int { return 1 }\n")
	stats, err = ReindexPackages(t.Context(), snap, db, cas, []string{pkgFoo}, readFileDisk, &Options{})
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("Reindex: %d errors", stats.Errors)
	}
	if !slices.Contains(stats.Changed, pkgFooTest) {
		t.Errorf("Reindex(%s).Changed = %v, want it to include the external test package %s", pkgFoo, stats.Changed, pkgFooTest)
	}
}
