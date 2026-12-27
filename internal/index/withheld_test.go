package index

import (
	"bytes"
	"context"
	"errors"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// withholdExport makes the export data of pkgPath fail to be written, as that
// of a tainted check can (see writeAndValidateExport).
func withholdExport(t *testing.T, pkgPath string) {
	t.Helper()
	write := writeUnitExport
	writeUnitExport = func(tpkg *types.Package, fset *token.FileSet) ([]byte, error) {
		if tpkg.Path() == pkgPath {
			return nil, errors.New("withheld")
		}
		return write(tpkg, fset)
	}
	t.Cleanup(func() { writeUnitExport = write })
}

func factsOf(t *testing.T, db *store.DB, cas *store.CAS, pkgPath string) []byte {
	t.Helper()
	p, err := db.GetUnit(context.Background(), store.Hash(pkgPath))
	if err != nil {
		t.Fatalf("GetUnit(%s): %v", pkgPath, err)
	}
	blob, ok, err := cas.Get(context.Background(), p.BlobKey)
	if err != nil || !ok {
		t.Fatalf("CAS.Get(%s) = %v, %v", pkgPath, ok, err)
	}
	u, err := store.DecodeUnitBlob(blob)
	if err != nil {
		t.Fatalf("DecodeUnitBlob(%s): %v", pkgPath, err)
	}
	return bytes.Clone(u.Facts)
}

// An importer of a package without export data is checked against its source,
// so a change of its API must reach the importer's report and facts.
func TestReindex_APIChangeOfAPackageWithWithheldExport(t *testing.T) {
	const pkgA, pkgB = "example.com/app/a", "example.com/app/b"
	const tail = "\n\nfunc broken() { var _ int = \"\" }\n"
	const decls = "package a\n\ntype T struct{}\n\nfunc (T) M() {}\n\ntype U struct{}\n\nfunc (U) M() {}\n\n"

	tests := []struct {
		name  string
		again func(dir string, db *store.DB, cas *store.CAS) error
	}{
		{"Reindex after a save", func(dir string, db *store.DB, cas *store.CAS) error {
			_, err := ReindexPackages(context.Background(), loadSnapshot(t, dir), db, cas, []string{pkgA}, readFileDisk, &Options{})
			return err
		}},
		{"Build", func(dir string, db *store.DB, cas *store.CAS) error {
			_, err := Build(context.Background(), loadSnapshot(t, dir), db, cas, &Options{})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withholdExport(t, pkgA)
			dir := t.TempDir()
			writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
			writeFile(t, dir, "a/a.go", decls+"func F(int) T { return T{} }"+tail)
			writeFile(t, dir, "b/b.go", "package b\n\nimport \"example.com/app/a\"\n\nfunc G() { a.F(1).M() }\n")
			snap, db, cas := buildReplaced(t, dir, &Options{})
			if got, _ := diagnosticsByFile(t, db, dir, false); len(got["b/b.go"]) != 0 {
				t.Fatalf("b/b.go after Build: diagnostics = %q, want none", got["b/b.go"])
			}
			if stale := stalePackages(t, snap, db, false); len(stale) != 0 {
				t.Fatalf("stale right after Build = %v, want none", stale)
			}
			facts := factsOf(t, db, cas, pkgB)

			writeFile(t, dir, "a/a.go", decls+"func F(string) U { return U{} }"+tail)
			if err := tt.again(dir, db, cas); err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}

			got, _ := diagnosticsByFile(t, db, dir, false)
			if msgs := got["b/b.go"]; len(msgs) != 1 || !strings.Contains(msgs[0], "cannot use 1") {
				t.Errorf("b/b.go: diagnostics = %q, want the argument F no longer takes", msgs)
			}
			if bytes.Equal(factsOf(t, db, cas, pkgB), facts) {
				t.Error("b's facts are unchanged, want its call of M to refer to U's")
			}
			if stale := stalePackages(t, loadSnapshot(t, dir), db, false); len(stale) != 0 {
				t.Errorf("stale afterwards = %v, want none", stale)
			}
		})
	}
}
