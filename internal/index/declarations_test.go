package index

import (
	"context"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

const (
	declPackage = "example.com/decl"
	declSource  = "package decl\n\nvar V = func() int { return 1 }\n\nfunc F() int { return V() }\n\nfunc G() {}\n"
)

// buildDecl indexes a module of one package holding declSource.
func buildDecl(t *testing.T) (dir string, db *store.DB, changed func() bool) {
	t.Helper()
	dir = t.TempDir()
	writeFile(t, dir, "go.mod", "module "+declPackage+"\n\ngo 1.26\n")
	writeFile(t, dir, "decl.go", declSource)
	snap := loadSnapshot(t, dir)
	db = openTestDB(t)
	if _, err := Build(context.Background(), snap, db, openTestCAS(t), &Options{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	changed = func() bool {
		t.Helper()
		got, err := PackageExportChanged(context.Background(), snap, db, declPackage, DefaultToolchainFingerprint(), "", false)
		if err != nil {
			t.Fatalf("PackageExportChanged: %v", err)
		}
		return got
	}
	return dir, db, changed
}

// Export data stays usable while the package's files declare what they did.
func TestPackageExportChanged_Declarations(t *testing.T) {
	tests := []struct {
		name, content string
		want          bool
	}{
		{"function body", "package decl\n\nvar V = func() int { return 1 }\n\nfunc F() int {\n\tn := V()\n\treturn n\n}\n\nfunc G() {}\n", false},
		{"comments and layout", "// Package decl is a fixture.\npackage decl\n\n// V is a fixture.\nvar V = func() int { return 1 }\n\n// F is a fixture.\nfunc F() int { return V() }\n\nfunc G() {}\n", false},
		{"function literal of a variable", "package decl\n\nvar V = func() int { return 2 }\n\nfunc F() int { return V() }\n\nfunc G() {}\n", true},
		{"signature", "package decl\n\nvar V = func() int { return 1 }\n\nfunc F() int { return V() }\n\nfunc G(int) {}\n", true},
		{"build constraint", "//go:build !plan9\n\n" + declSource, true},
		{"syntax error", "package decl\n\nvar V = func() int { return 1 }\n\nfunc F() int { return V( }\n\nfunc G() {}\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, _, changed := buildDecl(t)
			if changed() {
				t.Fatal("PackageExportChanged = true right after Build")
			}
			writeFile(t, dir, "decl.go", tt.content)
			if got := changed(); got != tt.want {
				t.Errorf("PackageExportChanged = %v, want %v", got, tt.want)
			}
		})
	}
}

// A record from before declarations were recorded says nothing about them.
func TestPackageExportChanged_UnrecordedDeclarations(t *testing.T) {
	dir, db, changed := buildDecl(t)
	pointer, err := db.GetUnit(context.Background(), store.Hash(declPackage))
	if err != nil {
		t.Fatalf("GetUnit: %v", err)
	}
	if pointer.DeclHash == 0 {
		t.Fatal("Build recorded no declaration hash")
	}
	pointer.DeclHash = 0
	if err := db.PutUnitPointersBatch(map[uint64]store.UnitPointer{store.Hash(declPackage): pointer}); err != nil {
		t.Fatalf("PutUnitPointersBatch: %v", err)
	}

	writeFile(t, dir, "decl.go", "package decl\n\nvar V = func() int { return 1 }\n\nfunc F() int { return 0 }\n\nfunc G() {}\n")
	if !changed() {
		t.Error("PackageExportChanged = false, want true")
	}
}
