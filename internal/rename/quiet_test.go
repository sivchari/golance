package rename

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

// The keys that reach a promoted field type-check only since Go 1.27; a key
// of a struct with a deeper member of the new name is found the same way.
func TestClashingKey_MemberOfTheNewName(t *testing.T) {
	const src = `package p

type U struct{ Next int }

type Embedding struct {
	Old int
	U
}

type Alone struct{ Old int }

var _ = Embedding{Old: 1}

var _ = []*Alone{{Old: 1}}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: make(map[ast.Expr]types.TypeAndValue)}
	pkg, err := (&types.Config{}).Check("p", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		literal string
		want    bool
	}{
		{literal: "Embedding{Old", want: true},
		{literal: "{{Old", want: false},
	} {
		offsets := map[int]bool{strings.Index(src, tt.literal) + len(tt.literal) - len("Old"): true}
		if got := clashingKey(fset, file, info, pkg, offsets, "Next"); got != tt.want {
			t.Errorf("clashingKey(%q) = %v, want %v", tt.literal, got, tt.want)
		}
	}
}
