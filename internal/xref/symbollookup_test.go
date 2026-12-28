package xref

import (
	"testing"

	"golang.org/x/tools/go/types/objectpath"
)

func TestSymbolLookup(t *testing.T) {
	r, snap, db, cas := newResolverAndStoreForDir(t, testModule)
	named, err := r.resolveNamed(t.Context(), pkgImpl, "Person")
	if err != nil {
		t.Fatal(err)
	}
	path, err := objectpath.For(named.Obj())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("declaration", func(t *testing.T) {
		r := New(db, cas, snap, false)
		loc, ok := r.TypeDeclaration(t.Context(), pkgImpl, string(path))
		file := goFile(t, snap, pkgImpl, "impl.go")
		line, col := identOccurrence(t, file, "Person")
		if !ok || loc.File != file || int(loc.Line) != line || int(loc.Col) != col {
			t.Errorf("TypeDeclaration = %v, %v, want Person at %s:%d:%d", loc, ok, file, line, col)
		}
	})
	t.Run("documentation", func(t *testing.T) {
		r := New(db, cas, snap, false)
		doc, ok := r.SymbolDoc(t.Context(), pkgImpl, string(path))
		const want = "Person implements Greeter via Greet.\n"
		if !ok || doc != want {
			t.Errorf("SymbolDoc = %q, %v, want %q", doc, ok, want)
		}
	})
	t.Run("missing declaration", func(t *testing.T) {
		r := New(db, cas, snap, false)
		if _, ok := r.TypeDeclaration(t.Context(), pkgImpl, "NoSuchObject"); ok {
			t.Error("TypeDeclaration found a nonexistent object")
		}
		if _, ok := r.TypeDeclaration(t.Context(), "example.com/xrefmod/nosuchpkg", "Foo"); ok {
			t.Error("TypeDeclaration found an unindexed package")
		}
	})
	t.Run("missing documentation", func(t *testing.T) {
		r := New(db, cas, snap, false)
		if _, ok := r.SymbolDoc(t.Context(), pkgImpl, "NoSuchObject"); ok {
			t.Error("SymbolDoc found a nonexistent object")
		}
	})
}
