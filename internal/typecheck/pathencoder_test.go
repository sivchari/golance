package typecheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/types/objectpath"

	"github.com/sivchari/golance/internal/typecheck"
)

// TestPathEncoderFor_AgreesWithObjectpath holds For, which answers some
// objects without asking objectpath and remembers the rest, to what objectpath
// answers for every object a package declares.
func TestPathEncoderFor_AgreesWithObjectpath(t *testing.T) {
	const src = `package p

const exportedConst, hiddenConst = 1, 2

var ExportedVar, hiddenVar = func(inClosure int) {}, func(inHidden int) {}

type T struct{ F, g int }

type hidden struct{ H int }

type List[E any] struct{ Head E }

type I interface{ M(named int) (result error) }

func (recv *T) M(param int) (result error) {
	local := param
	const localConst = 1
	type localType struct{ inLocal int }
	var v localType
	switch bound := any(v).(type) {
	case localType:
		_ = bound.inLocal + localConst + local
	}
	for key := range recv.F {
		func(inLiteral int) { _ = inLiteral + key }(key)
	}
	return nil
}

func Exported[E any](param E) {}

func unexported[E any](param E) (result E) { return param }

func (l List[E]) Len() int { var n int; return n }

var Expression = (*T).M
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Implicits: map[ast.Node]types.Object{}}
	if _, err := new(types.Config).Check("p", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	var objects []types.Object
	for _, obj := range info.Defs {
		if obj != nil {
			objects = append(objects, obj)
		}
	}
	for _, obj := range info.Implicits {
		objects = append(objects, obj)
	}

	var enc typecheck.PathEncoder
	// Twice, the second round answering from what the first remembered.
	for range 2 {
		for _, obj := range objects {
			want, wantErr := objectpath.For(obj)
			got, err := enc.For(obj)
			if got != want || (err == nil) != (wantErr == nil) {
				t.Errorf("For(%v at %v) = %q, %v; objectpath answers %q, %v", obj, fset.Position(obj.Pos()), got, err, want, wantErr)
			}
		}
	}
}
