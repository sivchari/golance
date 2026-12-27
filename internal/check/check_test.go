package check

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sivchari/golance/internal/overlay"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestEngine_Get_SyntaxErrorPartialAST covers (c): a syntax error in one
// declaration still yields a partial AST (with the rest of the package
// intact) plus a parse diagnostic, rather than a hard Get error.
func TestEngine_Get_SyntaxErrorPartialAST(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	path := filepath.Join(root, "broken", "broken.go")

	cp, err := e.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(cp.Files()) == 0 {
		t.Fatal("expected a partial AST even with a syntax error")
	}
	if cp.Package().Scope().Lookup("Good") == nil {
		t.Error("Good should still be checkable despite Bad's syntax error")
	}

	diags := Diagnostics(cp, e.reader)
	if len(diags) == 0 {
		t.Fatal("expected at least one parse diagnostic")
	}
	if diags[0].Severity != SeverityError {
		t.Errorf("parse diagnostic severity = %v, want SeverityError", diags[0].Severity)
	}
}

// A check tells which of its files fail to parse, and a package it did not
// read does not claim to.
func TestCheckedPackage_SyntaxError(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	for _, tt := range []struct {
		file string
		want bool
	}{
		{filepath.Join("broken", "broken.go"), true},
		{filepath.Join("basic", "basic.go"), false},
	} {
		path := filepath.Join(root, tt.file)
		cp, err := e.Get(context.Background(), path)
		if err != nil {
			t.Fatalf("Get %s: %v", tt.file, err)
		}
		if broken, known := cp.SyntaxError(path); broken != tt.want || !known {
			t.Errorf("SyntaxError(%s) = %v, %v, want %v, true", tt.file, broken, known, tt.want)
		}
		from := FromSource(cp.PkgPath(), cp.Dir(), cp.FileSet(), cp.Files(), cp.Package(), cp.Info(), nil)
		if _, known := from.SyntaxError(path); known {
			t.Errorf("SyntaxError(%s) of a package built from source claims to know", tt.file)
		}
	}
}

// TestEngine_Get_AdhocPackage covers Phase 3 of design-adhoc-packages.md:
// testdata/module/testdata/fixture is a directory graph.Load never reports
// (the go tool always excludes "testdata" directories from "./..."
// patterns), so GraphSource.PackageForFile falls all the way through to
// its ad-hoc synthesis. Get on one of its files must still succeed,
// joining same-package-clause siblings (a_fixture.go and b_fixture.go)
// while excluding a different-clause sibling (z_other.go), tag the result
// with an "adhoc:"-prefixed pkgPath, and surface an unresolvable import
// (c_badimport.go) as an ordinary diagnostic rather than an error from Get
// itself.
func TestEngine_Get_AdhocPackage(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	path := filepath.Join(root, "testdata", "fixture", "a_fixture.go")

	cp, err := e.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if !strings.HasPrefix(cp.PkgPath(), "adhoc:") {
		t.Errorf(`PkgPath() = %q, want an "adhoc:"-prefixed pkgPath`, cp.PkgPath())
	}
	if cp.Dir() != filepath.Dir(path) {
		t.Errorf("Dir() = %q, want %q", cp.Dir(), filepath.Dir(path))
	}

	scope := cp.Package().Scope()
	if scope.Lookup("Foo") == nil {
		t.Error("Foo (a_fixture.go) not found in the ad-hoc package's scope")
	}
	if scope.Lookup("Bar") == nil {
		t.Error("Bar (b_fixture.go, a same-package-clause sibling) not found in the ad-hoc package's scope")
	}
	if scope.Lookup("Baz") != nil {
		t.Error("Baz (z_other.go, a different package clause) must be excluded from the ad-hoc unit, but was found in scope")
	}

	diags := Diagnostics(cp, e.reader)
	if len(diags) == 0 {
		t.Fatal("want at least one diagnostic for c_badimport.go's unresolvable import, got none")
	}
}

// TestEngine_LRUEvictionAndFocus covers (f): non-focused packages are
// evicted LRU-first once the cache is at capacity, while the focused
// package is exempt.
func TestEngine_LRUEvictionAndFocus(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{Limits: &Limits{Closed: 2}})
	pkgFile := func(name string) string {
		return filepath.Join(root, "lru", name, name+".go")
	}

	ctx := context.Background()
	if _, err := e.Get(ctx, pkgFile("pkg1")); err != nil {
		t.Fatalf("Get pkg1: %v", err)
	}
	e.SetFocus(pkgFile("pkg1"))

	if _, err := e.Get(ctx, pkgFile("pkg2")); err != nil {
		t.Fatalf("Get pkg2: %v", err)
	}
	if _, err := e.Get(ctx, pkgFile("pkg3")); err != nil {
		t.Fatalf("Get pkg3: %v", err)
	}

	e.mu.Lock()
	_, hasPkg1 := e.cache[unitKey{dir: filepath.Dir(pkgFile("pkg1")), variant: variantBase}]
	_, hasPkg2 := e.cache[unitKey{dir: filepath.Dir(pkgFile("pkg2")), variant: variantBase}]
	_, hasPkg3 := e.cache[unitKey{dir: filepath.Dir(pkgFile("pkg3")), variant: variantBase}]
	size := len(e.cache)
	e.mu.Unlock()

	if !hasPkg1 {
		t.Error("focused pkg1 should not be evicted")
	}
	if hasPkg2 {
		t.Error("pkg2 should have been evicted (least recently used, non-focus)")
	}
	if !hasPkg3 {
		t.Error("pkg3 should be cached (most recently checked)")
	}
	if size != 2 {
		t.Errorf("cache size = %d, want 2 (Limits.Closed)", size)
	}
}

// openOverlayOnly opens path in ov with text, without ever writing it to
// disk — simulating a brand-new, never-saved file an editor just created.
func openOverlayOnly(ov *overlay.Overlay, path, text string) {
	ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI:        uri.File(path),
		LanguageID: "go",
		Version:    1,
		Text:       text,
	}})
}

// TestEngine_Get_UnsavedNewFileJoinsKnownPackage covers Phase 1's core
// case: a new .go file created in an editor, in a directory that is
// already a known package, joins that package and is type-checked as part
// of it even though it was never saved to disk.
func TestEngine_Get_UnsavedNewFileJoinsKnownPackage(t *testing.T) {
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{})
	newPath := filepath.Join(root, "overlaypkg", "newfile.go")
	openOverlayOnly(ov, newPath, "package overlaypkg\n\nfunc Bar() int { return 2 }\n")

	cp, err := e.Get(context.Background(), newPath)
	if err != nil {
		t.Fatalf("Get(new unsaved file): %v", err)
	}
	if cp.Package().Scope().Lookup("Bar") == nil {
		t.Error("Bar, declared only in the unsaved new file, not found in package scope")
	}
	if cp.Package().Scope().Lookup("Foo") == nil {
		t.Error("Foo, declared in the pre-existing on-disk file, not found in package scope")
	}
	if text, ok := cp.FileText(newPath); !ok || len(text) == 0 {
		t.Errorf("FileText(%s) = (%q, %v), want the overlay content and ok=true", newPath, text, ok)
	}
}

// TestEngine_Get_UnsavedNewFileWrongPackageClauseExcluded covers the
// complementary edge case: an unsaved new file in a known package's
// directory whose package clause names a different package is excluded
// from that package's file set, exactly as an on-disk file with a
// mismatched package clause already is.
func TestEngine_Get_UnsavedNewFileWrongPackageClauseExcluded(t *testing.T) {
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{})
	wrongPath := filepath.Join(root, "overlaypkg", "wrongclause.go")
	openOverlayOnly(ov, wrongPath, "package wrong\n\nfunc Baz() int { return 3 }\n")

	basicPath := filepath.Join(root, "overlaypkg", "overlaypkg.go")
	cp, err := e.Get(context.Background(), basicPath)
	if err != nil {
		t.Fatalf("Get(overlaypkg.go): %v", err)
	}
	if cp.Package().Scope().Lookup("Foo") == nil {
		t.Error("Foo should still be checkable despite the mismatched-package sibling file")
	}
	if cp.Package().Scope().Lookup("Baz") != nil {
		t.Error("Baz, declared in a file with a mismatched package clause, should not join the package")
	}
	if _, ok := cp.FileText(wrongPath); ok {
		t.Errorf("FileText(%s) ok = true, want false: the mismatched-clause file should not be part of the checked package", wrongPath)
	}
}

// A file that is neither on disk nor open, in a directory SnapshotSource has
// never heard of, has no package: there is nothing to check.
func TestEngine_Get_UnknownFileStillFails(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	unknownPath := filepath.Join(root, "totally-unknown-dir", "standalone.go")

	if _, err := e.Get(context.Background(), unknownPath); err == nil {
		t.Fatal("Get(a file with no content in an unknown directory) succeeded, want an error")
	}
}

// TestEngine_Get_InPackageTestFileJoinsPackage covers the second symptom
// the directory fallback fixes: an on-disk in-package "_test.go" file is
// never in the import graph's GoFiles (packages.Load without Tests:true
// omits test files from a package's GoFiles entirely, see
// internal/graph.loadMode), so GraphSource's exact-path lookup alone never
// resolves it. The directory fallback makes it resolve to the enclosing
// package, letting check.Engine.resolveFiles's existing same-package-name
// filtering fold it into the checked unit like any other sibling file.
func TestEngine_Get_InPackageTestFileJoinsPackage(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	testFile := filepath.Join(root, "withtests", "withtests_test.go")

	cp, err := e.Get(context.Background(), testFile)
	if err != nil {
		t.Fatalf("Get(in-package _test.go file): %v", err)
	}
	if cp.Package().Scope().Lookup("TestOnlyHelper") == nil {
		t.Error("TestOnlyHelper, declared only in the in-package _test.go file, not found in package scope")
	}
	if cp.Package().Scope().Lookup("Value") == nil {
		t.Error("Value, declared in the base file, not found in package scope")
	}
	if _, ok := cp.FileText(testFile); !ok {
		t.Errorf("FileText(%s) ok = false, want true: the in-package test file should be part of the checked package", testFile)
	}
}

// TestEngine_Get_ExternalTestPackageResolvesBaseExported covers the core of
// external "_test" package support: Get on the "package withtests_test"
// file resolves to a distinct unit (a pkgPath GraphSource never reports for
// any real package, so it is excluded from graph/index lookups by
// construction — the same scope guard ad-hoc packages already rely on, see
// TestEngine_Get_AdhocPackage) whose files see the base package's exported
// declarations through the ordinary dependency importer.
func TestEngine_Get_ExternalTestPackageResolvesBaseExported(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	extFile := filepath.Join(root, "withtests", "withtests_ext_test.go")

	cp, err := e.Get(context.Background(), extFile)
	if err != nil {
		t.Fatalf("Get(withtests_ext_test.go): %v", err)
	}

	if cp.PkgPath() == "example.com/checkmod/withtests" {
		t.Errorf("PkgPath() = %q, want a distinct identity from the base package", cp.PkgPath())
	}
	src, ok := e.snap.(*GraphSource)
	if !ok {
		t.Fatalf("snapshot source = %T, want *GraphSource", e.snap)
	}
	if _, ok := src.idx.Load().snap.Package(cp.PkgPath()); ok {
		t.Errorf("snap.Package(%q) resolved, want the external test unit's pkgPath to be unknown to the import graph (scope guard: excluded from index/xref lookups by construction)", cp.PkgPath())
	}

	scope := cp.Package().Scope()
	if scope.Lookup("UsesBaseExported") == nil {
		t.Error("UsesBaseExported, declared in the external test file, not found in its scope")
	}
	if scope.Lookup("ExternalOnly") == nil {
		t.Error("ExternalOnly, declared in the external test file, not found in its scope")
	}
	if scope.Lookup("Value") != nil {
		t.Error("Value should not be a direct member of the external test unit's own scope (it is imported, not declared here)")
	}
	if scope.Lookup("TestOnlyHelper") != nil {
		t.Error("TestOnlyHelper, declared in the in-package _test.go file, must not leak into the external test unit")
	}

	if diags := Diagnostics(cp, e.reader); len(diags) != 0 {
		t.Errorf("Diagnostics = %v, want none: UsesBaseExported's call to withtests.Value should resolve cleanly", diags)
	}
}

// TestEngine_Get_ExternalTestPackageUnexportedSymbolIsTypeError covers the
// flip side: an external test file referencing its base package's
// unexported declaration gets a type error, exactly as go/types itself
// would reject it from any other importer — proving the external unit
// really does resolve the base package by ordinary package-boundary rules
// (only exported declarations visible), not by some looser same-directory
// shortcut.
func TestEngine_Get_ExternalTestPackageUnexportedSymbolIsTypeError(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	extFile := filepath.Join(root, "exttest", "exttest_ext_test.go")

	cp, err := e.Get(context.Background(), extFile)
	if err != nil {
		t.Fatalf("Get(exttest_ext_test.go): %v", err)
	}

	if cp.Package().Scope().Lookup("UsesExported") == nil {
		t.Error("UsesExported not found in the external test unit's scope")
	}

	diags := Diagnostics(cp, e.reader)
	if len(diags) == 0 {
		t.Fatal("want a type error for exttest.unexported, an unexported symbol referenced across the package boundary, got none")
	}
}

// TestEngine_Get_ExternalTestPackageCachedIndependently covers the cache
// key extension unitKey exists for: a directory's base and external test
// units are cached as two independent entries, not one clobbering the
// other.
func TestEngine_Get_ExternalTestPackageCachedIndependently(t *testing.T) {
	e, root := newTestEngine(t, overlay.New(), Options{})
	dir := filepath.Join(root, "withtests")
	baseFile := filepath.Join(dir, "withtests.go")
	extFile := filepath.Join(dir, "withtests_ext_test.go")

	baseCP, err := e.Get(context.Background(), baseFile)
	if err != nil {
		t.Fatalf("Get(withtests.go): %v", err)
	}
	extCP, err := e.Get(context.Background(), extFile)
	if err != nil {
		t.Fatalf("Get(withtests_ext_test.go): %v", err)
	}

	e.mu.Lock()
	_, hasBase := e.cache[unitKey{dir: dir, variant: variantBase}]
	_, hasExt := e.cache[unitKey{dir: dir, variant: variantExternalTest}]
	e.mu.Unlock()

	if !hasBase {
		t.Error("base unit missing from the cache")
	}
	if !hasExt {
		t.Error("external test unit missing from the cache")
	}
	if baseCP.PkgPath() == extCP.PkgPath() {
		t.Errorf("base and external test units share pkgPath %q, want distinct identities", baseCP.PkgPath())
	}
	if baseCP.Package().Scope().Lookup("ExternalOnly") != nil {
		t.Error("the base unit's own scope must not have picked up the external unit's ExternalOnly")
	}
}

// TestEngine_Invalidate_InvalidatesBothVariants covers the debounce side of
// unitKey: once a directory's external test unit has been resolved at
// least once (via Get, as it would be right after an editor opens it),
// Invalidate(dir) — called for an edit to either file — reschedules both
// variants, not just the base one.
func TestEngine_Invalidate_InvalidatesBothVariants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		seen := make(map[string]bool)

		e, root := newTestEngine(t, overlay.New(), Options{
			OnResult: func(r *Result) {
				mu.Lock()
				seen[r.PkgPath] = true
				mu.Unlock()
			},
		})
		dir := filepath.Join(root, "withtests")
		baseFile := filepath.Join(dir, "withtests.go")
		extFile := filepath.Join(dir, "withtests_ext_test.go")

		ctx := context.Background()
		baseCP, err := e.Get(ctx, baseFile)
		if err != nil {
			t.Fatalf("Get(withtests.go): %v", err)
		}
		extCP, err := e.Get(ctx, extFile)
		if err != nil {
			t.Fatalf("Get(withtests_ext_test.go): %v", err)
		}

		// The two Gets published both units; only what follows counts.
		mu.Lock()
		clear(seen)
		mu.Unlock()
		e.Invalidate(dir)
		e.Wait()

		mu.Lock()
		defer mu.Unlock()
		if !seen[baseCP.PkgPath()] {
			t.Errorf("Invalidate(dir) never republished the base unit (%q)", baseCP.PkgPath())
		}
		if !seen[extCP.PkgPath()] {
			t.Errorf("Invalidate(dir) never republished the external test unit (%q)", extCP.PkgPath())
		}
	})
}

// A file whose package clause does not parse is in no package, but its syntax
// error is still reported, by the unit of its directory.
func TestEngine_Get_FileWithoutPackageClause(t *testing.T) {
	const broken = "packag x\n\nimport \"example.com/nowhere\"\n\nfunc F() {}\n"
	tests := []struct {
		name, dir, file string
		pkg             string // the name of what is left of the package
	}{
		{"beside another file", "basic", "extra.go", "basic"},
		{"alone", "overlaypkg", "overlaypkg.go", ""},
		{"in a directory the graph never loaded", "later", "new.go", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ov := overlay.New()
			e, root := newTestEngine(t, ov, Options{})
			path := filepath.Join(root, tt.dir, tt.file)
			openOverlayOnly(ov, path, broken)

			cp, err := e.Get(context.Background(), path)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}

			diags := Diagnostics(cp, e.reader)
			if len(diags) != 1 || diags[0].File != path || diags[0].Source != SourceSyntax || !strings.HasPrefix(diags[0].Message, "expected 'package'") {
				t.Errorf("diagnostics = %+v, want the clause's syntax error of %s", diags, path)
			}
			if files := newResult(cp, diags).Files; !slices.Contains(files, path) {
				t.Errorf("result speaks for %v, want %s among them", files, path)
			}
			if got := cp.Package().Name(); got != tt.pkg {
				t.Errorf("package name = %q, want %q", got, tt.pkg)
			}
		})
	}
}

// An editor may open a new file before it creates the file's directory.
func TestEngine_Get_NewFileInAMissingDirectory(t *testing.T) {
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{})
	path := filepath.Join(root, "later", "new.go")
	openOverlayOnly(ov, path, "package later\n\nfunc F() int { return \"\" }\n")

	cp, err := e.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	diags := Diagnostics(cp, e.reader)
	if len(diags) != 1 || diags[0].File != path || !strings.HasPrefix(diags[0].Message, "cannot use") {
		t.Errorf("diagnostics = %+v, want the type error of %s", diags, path)
	}
	if got := cp.Package().Name(); got != "later" {
		t.Errorf("package name = %q, want %q", got, "later")
	}
}
