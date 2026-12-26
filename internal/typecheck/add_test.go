package typecheck

import (
	"go/token"
	"go/types"
	"testing"
)

// What is decoded after a package is added refers to that very package, and a
// path the cache already has is not replaced.
func TestCache_Add(t *testing.T) {
	dep := types.NewPackage("example.com/dep", "dep")
	name := types.NewTypeName(token.NoPos, dep, "T", nil)
	types.NewNamed(name, types.Typ[types.Int], nil)
	dep.Scope().Insert(name)
	dep.MarkComplete()

	user := types.NewPackage("example.com/user", "user")
	user.Scope().Insert(types.NewVar(token.NoPos, user, "V", name.Type()))
	user.SetImports([]*types.Package{dep})
	user.MarkComplete()
	blob, err := WriteExport(user, token.NewFileSet())
	if err != nil {
		t.Fatalf("WriteExport: %v", err)
	}

	c := NewCache()
	if !c.Add(dep) {
		t.Fatal("Add to an empty cache = false")
	}
	if c.Add(types.NewPackage(dep.Path(), dep.Name())) {
		t.Error("Add of a path the cache has = true")
	}
	if got, ok := c.Lookup(dep.Path()); !ok || got != dep {
		t.Errorf("Lookup = %p, %t; want the package added first", got, ok)
	}
	decoded, err := ReadExport(blob, token.NewFileSet(), user.Path(), c)
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	if got := decoded.Scope().Lookup("V").Type(); got != name.Type() {
		t.Errorf("V's type = %v of another package than the one added", got)
	}
}
