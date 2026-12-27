package langfeat

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

const trimmedSource = `// Package p is documented.
package p

import "fmt"

// Limit is a limit.
const Limit = 10 // trailing

// Group of values.
const (
	A, B = 1, 2
	// C is documented.
	C = "c" // and trailed
)

// T is a type.
type T[E any] struct {
	// Name is a name.
	Name string ` + "`json:\"name\"`" + `
	Size int    // Size trails.
	fmt.Stringer
}

type (
	// I is an interface.
	I interface {
		// M does.
		M(x int) error // M trails.
	}
	Alias = T[int] // Alias trails.
)

var v int // v trails.

// F does.
func F(a int) (b int) {
	// local is above.
	local := a
	x := 1 // trails x
	y := 2
	// Inner is a local type.
	type Inner struct{ F int }
	return local + x + y
}

// Method does.
func (t *T[E]) Method() {}

type S struct {
	Old int // Deprecated: trails.
	// Deprecated: above.
	Older int
}

const (
	New    = 1
	Legacy = 2 // Deprecated: in a group.
)

func G() {
	// Deprecated: local.
	const local = 1
	_ = local
}

// Deprecated: whole group.
var (
	g1 int
	g2 int
)
/* Deprecated: in a block comment. */
func H() {}

func last() {} // Deprecated: trailing a func.
`

// Whenever a declaration's doc says it is deprecated, the comments around it
// must say so too: they are all that is looked at first.
func TestMentionsAround_CoversWhatDocsSay(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", trimmedSource, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	deprecated := 0
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id == file.Name {
			return true
		}
		d := Declaration{Fset: fset, File: file, Pos: id.Pos()}
		if strings.Contains(declarationDoc(fset, file, declaringPath(d), d.Pos), "Deprecated:") {
			deprecated++
			if !mentionsAround(file, id.Pos(), "Deprecated:") {
				t.Errorf("%s at %s: mentionsAround = false, want true", id.Name, fset.Position(id.Pos()))
			}
		}
		if id.Name == "Limit" && mentionsAround(file, id.Pos(), "Deprecated:") {
			t.Errorf("Limit: mentionsAround = true, want false")
		}
		return true
	})
	if deprecated < 7 {
		t.Errorf("%d names are documented as deprecated, want at least 7", deprecated)
	}
}

func TestDeclarationTrimmed_SaysWhatTheWholeFileSays(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", trimmedSource, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	var idents []*ast.Ident
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id != file.Name {
			idents = append(idents, id)
		}
		return true
	})

	describe := func(d Declaration) [4]string {
		return [4]string{declarationDoc(d.Fset, d.File, declaringPath(d), d.Pos), typeSource(d), constExpr(d), fieldTag(d)}
	}
	for _, id := range idents {
		whole := Declaration{Fset: fset, File: file, Pos: id.Pos()}
		trimmed := whole.Trimmed()
		if got, want := describe(trimmed), describe(whole); got != want {
			t.Errorf("%s at %s: trimmed = %q, want %q", id.Name, fset.Position(id.Pos()), got, want)
		}
		if len(trimmed.File.Decls) != 1 {
			t.Errorf("%s at %s: trimmed file keeps %d declarations, want 1", id.Name, fset.Position(id.Pos()), len(trimmed.File.Decls))
		}
	}
}
