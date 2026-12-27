package index

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/store"
)

// diagnosticsByFile returns "line: message" of every diagnostic db records, by
// the file's path relative to dir, and the packages recorded as unresolved.
func diagnosticsByFile(t *testing.T, db *store.DB, dir string, relative bool) (byFile map[string][]string, unresolved []string) {
	t.Helper()
	reports, err := Reports(db, dir, relative)
	if err != nil {
		t.Fatalf("Reports: %v", err)
	}
	byFile = make(map[string][]string)
	for _, r := range reports {
		if r.Unresolved {
			unresolved = append(unresolved, r.PkgPath)
		}
		for _, d := range r.Diagnostics {
			rel, err := filepath.Rel(dir, d.File)
			if err != nil {
				t.Fatalf("Rel(%s): %v", d.File, err)
			}
			byFile[filepath.ToSlash(rel)] = append(byFile[filepath.ToSlash(rel)], fmt.Sprintf("%d: %s", d.StartLine+1, d.Message))
		}
	}
	for _, msgs := range byFile {
		slices.Sort(msgs)
	}
	slices.Sort(unresolved)
	return byFile, unresolved
}

func checkDiagnostics(t *testing.T, got, want map[string][]string) {
	t.Helper()
	for file, msgs := range want {
		if !slices.Equal(got[file], msgs) {
			t.Errorf("%s: diagnostics = %q, want %q", file, got[file], msgs)
		}
	}
	for file, msgs := range got {
		if _, ok := want[file]; !ok {
			t.Errorf("%s: diagnostics = %q, want none", file, msgs)
		}
	}
}

func brokenModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "lib/lib.go", "package lib\n\nfunc Old() int { return 1 }\n")
	writeFile(t, dir, "use/use.go", "package use\n\nimport \"example.com/app/lib\"\n\nvar V = lib.New()\n")
	writeFile(t, dir, "use/use_test.go", "package use\n\nvar inTest int = \"a\"\n")
	writeFile(t, dir, "use/external_test.go", "package use_test\n\nvar external int = \"b\"\n")
	writeFile(t, dir, "onlytests/a_test.go", "package onlytests\n\nvar only int = \"c\"\n")
	writeFile(t, dir, "syntax/syntax.go", "package syntax\n\nfunc F( {}\n")
	writeFile(t, dir, "tagged/tagged.go", "package tagged\n")
	writeFile(t, dir, "tagged/other_test.go", "//go:build never\n\npackage tagged\n\nvar never int = \"d\"\n")
	writeFile(t, dir, "tagged/other.go", "//go:build never\n\npackage tagged\n\nvar neverToo int = \"e\"\n")
	writeFile(t, dir, "missing/missing.go", "package missing\n\nimport \"example.com/nowhere\"\n\nvar V = nowhere.V\n")
	writeFile(t, dir, "clean/clean.go", "package clean\n")
	writeFile(t, dir, "twice/twice.go", "package twice\n\nvar X int\n\nvar X string\n")
	return dir
}

func TestReports_Build(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(fmt.Sprintf("relative=%v", relative), func(t *testing.T) {
			dir := brokenModule(t)
			_, db, _ := buildReplaced(t, dir, &Options{RelativePaths: relative})

			got, unresolved := diagnosticsByFile(t, db, dir, relative)
			delete(got, "syntax/syntax.go")
			// The rest of this message is the importer's own.
			if msgs := got["missing/missing.go"]; len(msgs) != 1 || !strings.HasPrefix(msgs[0], "3: could not import example.com/nowhere ") {
				t.Errorf("missing/missing.go: diagnostics = %q, want one failed import", msgs)
			}
			delete(got, "missing/missing.go")
			checkDiagnostics(t, got, map[string][]string{
				"use/use.go":           {"5: undefined: lib.New"},
				"use/use_test.go":      {`3: cannot use "a" (untyped string constant) as int value in variable declaration`},
				"use/external_test.go": {`3: cannot use "b" (untyped string constant) as int value in variable declaration`},
				"onlytests/a_test.go":  {`3: cannot use "c" (untyped string constant) as int value in variable declaration`},
				"twice/twice.go":       {"3: X redeclared in this block (see details)", "5: X redeclared in this block"},
			})
			checkRelatedFiles(t, db, dir, relative, filepath.Join(dir, "twice", "twice.go"))
			if want := []string{"example.com/app/missing"}; !slices.Equal(unresolved, want) {
				t.Errorf("unresolved packages = %v, want %v", unresolved, want)
			}
		})
	}
}

// checkRelatedFiles checks that the locations twice.go's diagnostics point to
// are in want, and that a relative database stores no path under dir.
func checkRelatedFiles(t *testing.T, db *store.DB, dir string, relative bool, want string) {
	t.Helper()
	reports, err := Reports(db, dir, relative)
	if err != nil {
		t.Fatalf("Reports: %v", err)
	}
	var related int
	for _, r := range reports {
		for _, d := range r.Diagnostics {
			if d.File != want {
				continue
			}
			for _, rel := range d.Related {
				related++
				if rel.File != want {
					t.Errorf("related file = %q, want %q", rel.File, want)
				}
			}
		}
	}
	if related != 2 {
		t.Errorf("related locations = %d, want each of the two diagnostics to name the other", related)
	}
	raw, err := db.Reports()
	if err != nil {
		t.Fatalf("Reports: %v", err)
	}
	for _, b := range raw {
		if relative && strings.Contains(string(b), dir) {
			t.Errorf("stored report %s holds an absolute path", b)
		}
	}
}

func TestReports_SyntaxError(t *testing.T) {
	dir := brokenModule(t)
	_, db, _ := buildReplaced(t, dir, &Options{})
	reports, err := Reports(db, dir, false)
	if err != nil {
		t.Fatalf("Reports: %v", err)
	}
	for _, r := range reports {
		if r.PkgPath == "example.com/app/syntax" {
			if len(r.Diagnostics) == 0 || r.Diagnostics[0].Source != check.SourceSyntax {
				t.Errorf("diagnostics = %+v, want a syntax error first", r.Diagnostics)
			}
			return
		}
	}
	t.Error("no report for the package with a syntax error")
}

func TestReports_FollowReindex(t *testing.T) {
	const broken = "package lib\n\nfunc Old() int { return 1 }\n"
	const fixed = "package lib\n\nfunc New() int { return 1 }\n"

	dir := brokenModule(t)
	snap, db, cas := buildReplaced(t, dir, &Options{})
	reindex := func(content string) Stats {
		t.Helper()
		writeFile(t, dir, "lib/lib.go", content)
		stats, err := ReindexPackages(context.Background(), snap, db, cas, []string{"example.com/app/lib"}, readFileDisk, &Options{})
		if err != nil {
			t.Fatalf("Reindex: %v", err)
		}
		return stats
	}
	useErrors := func() []string {
		t.Helper()
		got, _ := diagnosticsByFile(t, db, dir, false)
		return got["use/use.go"]
	}

	reindex(fixed)
	if got := useErrors(); len(got) != 0 {
		t.Errorf("after the dependency gained the function: %q, want none", got)
	}
	reindex(broken)
	if got, want := useErrors(), []string{"5: undefined: lib.New"}; !slices.Equal(got, want) {
		t.Errorf("after reverting: %q, want %q", got, want)
	}
	// Both versions are in the CAS now, errors included.
	if stats := reindex(fixed); stats.TypeChecked != 0 {
		t.Errorf("TypeChecked = %d, want 0 for content built before", stats.TypeChecked)
	}
	if got := useErrors(); len(got) != 0 {
		t.Errorf("after a CAS hit on the fixed version: %q, want none", got)
	}
	reindex(broken)
	if got, want := useErrors(), []string{"5: undefined: lib.New"}; !slices.Equal(got, want) {
		t.Errorf("after a CAS hit on the broken version: %q, want %q", got, want)
	}
}

// A file that a build constraint comes to exclude is still among the graph's
// files until the graph is loaded again.
func TestReports_FileExcludedSinceGraphLoad(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "p/a.go", "package p\n\nvar V = 1\n")
	writeFile(t, dir, "p/b.go", "package p\n\nvar V = 2\n")
	snap, db, cas := buildReplaced(t, dir, &Options{})
	if got, _ := diagnosticsByFile(t, db, dir, false); len(got) == 0 {
		t.Fatal("no diagnostics for a redeclared variable")
	}

	writeFile(t, dir, "p/b.go", "//go:build never\n\npackage p\n\nvar V = 2\n")
	if _, err := ReindexPackages(context.Background(), snap, db, cas, []string{"example.com/app/p"}, readFileDisk, &Options{}); err != nil {
		t.Fatalf("Reindex: %v", err)
	}

	got, _ := diagnosticsByFile(t, db, dir, false)
	checkDiagnostics(t, got, nil)
}

// The module's Go version decides which language features are errors, and
// changes no file of its packages.
func TestReports_GoVersion(t *testing.T) {
	dir := t.TempDir()
	goMod := func(version string) {
		writeFile(t, dir, "go.mod", "module example.com/app\n\ngo "+version+"\n")
	}
	goMod("1.21")
	writeFile(t, dir, "loop/loop.go", "package loop\n\nfunc F() {\n\tfor range 10 {\n\t}\n}\n")
	writeFile(t, dir, "loop/loop_test.go", "package loop_test\n\nfunc G() {\n\tfor range 10 {\n\t}\n}\n")
	snap, db, cas := buildReplaced(t, dir, &Options{})
	got, _ := diagnosticsByFile(t, db, dir, false)
	want := []string{"4: cannot range over 10 (untyped int constant): requires go1.22 or later"}
	checkDiagnostics(t, got, map[string][]string{"loop/loop.go": want, "loop/loop_test.go": want})

	goMod("1.22")
	stale := stalePackages(t, snap, db, false)
	if wantStale := []string{"example.com/app/loop", "example.com/app/loop_test"}; !slices.Equal(stale, wantStale) {
		t.Fatalf("stale = %v, want %v", stale, wantStale)
	}
	if _, err := Build(context.Background(), loadSnapshot(t, dir), db, cas, &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	got, _ = diagnosticsByFile(t, db, dir, false)
	checkDiagnostics(t, got, map[string][]string{})
}

// TestDecodeReport_UntypedRecorded pins that a report recorded with errors
// about operands without a type is read without them.
func TestDecodeReport_UntypedRecorded(t *testing.T) {
	encoded, err := json.Marshal(Report{PkgPath: "p", Diagnostics: []check.Diag{
		{Message: "cannot use f() (value of type invalid type) as int value", Source: check.SourceCompiler},
		{Message: "undefined: y", Source: check.SourceCompiler},
	}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	r, err := DecodeReport(encoded, t.TempDir(), false)
	if err != nil {
		t.Fatalf("DecodeReport: %v", err)
	}
	if len(r.Diagnostics) != 1 || r.Diagnostics[0].Message != "undefined: y" {
		t.Errorf("diagnostics = %+v, want the undefined name only", r.Diagnostics)
	}
}
