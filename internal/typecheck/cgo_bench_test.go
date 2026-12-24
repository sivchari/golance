package typecheck

import (
	"fmt"
	"go/token"
	"go/types"
	"testing"
)

// BenchmarkDropCgoFollowUps measures filtering one error of a package with a
// large import closure, the state of a file being typed.
func BenchmarkDropCgoFollowUps(b *testing.B) {
	const packages, typesPerPackage = 300, 30
	imports := make([]*types.Package, 0, packages)
	for i := range packages {
		pkg := types.NewPackage(fmt.Sprintf("example.com/dep%d", i), fmt.Sprintf("dep%d", i))
		for j := range typesPerPackage {
			obj := types.NewTypeName(token.NoPos, pkg, fmt.Sprintf("T%d", j), nil)
			types.NewNamed(obj, types.Typ[types.Int], nil)
			pkg.Scope().Insert(obj)
		}
		pkg.SetImports(imports[max(0, i-3):i])
		imports = append(imports, pkg)
	}
	root := types.NewPackage("example.com/root", "root")
	root.SetImports(imports)

	for _, bm := range []struct{ name, msg string }{
		{"basic", `cannot use "x" (untyped string constant) as int value in variable declaration`},
		{"qualified", "cannot use v (variable of type dep7.T3) as string value in argument to f"},
		// Naming no package searches the whole import closure.
		{"unresolved", "cannot use v (variable of type nosuch.T) as string value in argument to f"},
		{"other", "undefined: x"},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			errs := make([]types.Error, 1)
			for b.Loop() {
				errs[0] = types.Error{Msg: bm.msg}
				if len(dropCgoFollowUps(root, errs[:1])) != 1 {
					b.Fatal("the error was dropped")
				}
			}
		})
	}
}
