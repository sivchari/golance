package golance_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/overlay"
)

// selectorIdentPosition returns the LSP position of the first
// (1-based) "pkgAlias.sel" selector's Sel identifier in path, read and
// parsed fresh from disk — a precise query position for "Go to Definition"
// on a specific cross-package reference, unambiguous even when sel is also
// a locally-declared identifier elsewhere in the same file (as with
// internal/store.Open alongside bbolt.Open, immediately below it).
func selectorIdentPosition(t *testing.T, path, pkgAlias, sel string) protocol.Position {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, data, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var positions []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		se, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := se.X.(*ast.Ident)
		if !ok || id.Name != pkgAlias || se.Sel.Name != sel {
			return true
		}
		positions = append(positions, se.Sel.Pos())
		return true
	})
	if len(positions) == 0 {
		t.Fatalf("%s: no occurrence of %s.%s", path, pkgAlias, sel)
	}
	return posAtOffset(t, path, fset, data, positions[0])
}

// declPosition returns the LSP position of name's own top-level func/type/
// const/var declaring identifier in path — the ground truth for the live
// server's definition result, derived by parsing the real target file rather
// than hardcoding a version-fragile line/column constant.
func declPosition(t *testing.T, path, name string) protocol.Position {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, data, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	found := topLevelDeclIdent(f, name)
	if found == nil {
		t.Fatalf("no top-level func/type/const/var declaration named %q in %s", name, path)
	}
	return posAtOffset(t, path, fset, data, found.Pos())
}

// posAtOffset converts pos (valid in fset, which parsed data from path)
// into the LSP (UTF-16) position textDocument/definition results use.
func posAtOffset(t *testing.T, path string, fset *token.FileSet, data []byte, pos token.Pos) protocol.Position {
	t.Helper()
	tf := fset.File(pos)
	offset := tf.Offset(pos)
	p, ok := overlay.UTF16PositionForByteOffset(data, offset)
	if !ok {
		t.Fatalf("%s: offset %d out of range", path, offset)
	}
	return p
}

// topLevelDeclIdent returns the declaring identifier of the top-level
// func, type, const, or var named name in f, or nil if absent.
func topLevelDeclIdent(f *ast.File, name string) *ast.Ident {
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name == name {
				return d.Name
			}
		case *ast.GenDecl:
			if id := genDeclIdent(d, name); id != nil {
				return id
			}
		}
	}
	return nil
}

// genDeclIdent returns the declaring identifier named name inside a
// type/const/var declaration block, or nil. A const/var spec can declare
// several names at once; every one is checked.
func genDeclIdent(d *ast.GenDecl, name string) *ast.Ident {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name.Name == name {
				return s.Name
			}
		case *ast.ValueSpec:
			for _, n := range s.Names {
				if n.Name == name {
					return n
				}
			}
		}
	}
	return nil
}
