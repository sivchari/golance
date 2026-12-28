package server

import (
	"fmt"
	"go/ast"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

func TestDeclarationAt_KeepsADeclarationWhileItsFileIsUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.go")
	write := func(doc string) {
		t.Helper()
		src := fmt.Sprintf("package p\n\n// F %s.\nfunc F() {}\n\nfunc G() {}\n", doc)
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{connection: &connection{overlay: overlay.New()}}
	site := declSite{file: path, line: 4, col: 6, name: "F"}
	declared := func() (doc string, file any) {
		t.Helper()
		decl, ok := s.declarationAt(site, map[string]parsedFile{})
		if !ok {
			t.Fatal("declarationAt found nothing")
		}
		if n := len(decl.File.Decls); n != 1 {
			t.Fatalf("the kept file has %d declarations, want 1", n)
		}
		fn, ok := decl.File.Decls[0].(*ast.FuncDecl)
		if !ok {
			t.Fatalf("the kept declaration is %T", decl.File.Decls[0])
		}
		return fn.Doc.Text(), decl.File
	}

	write("does")
	doc, first := declared()
	if doc != "F does.\n" {
		t.Errorf("doc = %q", doc)
	}
	if _, again := declared(); again != first {
		t.Error("an unchanged file was read again")
	}

	write("did")
	if doc, _ := declared(); doc != "F did.\n" {
		t.Errorf("doc after the file changed = %q, want the new one", doc)
	}
}

func TestDeclCache_HoldsNoMoreThanItsLimit(t *testing.T) {
	var c declCache
	for i := range declKept * 3 {
		c.put(declSite{line: uint32(i)}, 1, langfeat.Declaration{})
	}
	if len(c.kept) != declKept {
		t.Errorf("%d declarations kept, want %d", len(c.kept), declKept)
	}
	last := declSite{line: declKept*3 - 1}
	if _, ok := c.get(last, 1); !ok {
		t.Error("the declaration put last is not kept")
	}
	if _, ok := c.get(last, 2); ok {
		t.Error("a declaration of another text is returned")
	}
}
