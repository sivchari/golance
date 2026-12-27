package check

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// parityFile has the kinds of declarations a definition is asked about: each
// function uses names of the file, of its own body and of no file at all.
const parityFile = `package p

type Shape interface{ Area() int }

type Square struct{ side int }

func (s Square) Area() int { return s.side * s.side }

type List[T any] struct{ items []T }

func (l *List[T]) Push(v T) { l.items = append(l.items, v) }

const limit = 3

var total = limit

func Sum(values ...int) (sum int) {
loop:
	for i, v := range values {
		if i > limit {
			break loop
		}
		sum += v
	}
	return sum
}

func Describe(x any) int {
	switch x := x.(type) {
	case Square:
		return x.Area()
	case Shape:
		return x.Area() + limit
	}
	return total
}

func Use() int {
	var l List[int]
	l.Push(total)
	total := Sum(l.items...)
	add := func(limit int) int { return total + limit }
	return add(Describe(Square{side: total}))
}
`

type textEdit struct {
	name string
	text string // parityFile after the edit
}

// parityEdits returns edits inside each function of parityFile: a shadowing
// declaration ahead of the body, a use after it, and some that change what
// names of the body refer to.
func parityEdits(t *testing.T) []textEdit {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "a.go", parityFile, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	var edits []textEdit
	insert := func(name string, at token.Pos, text string) {
		offset := fset.Position(at).Offset
		edits = append(edits, textEdit{name, parityFile[:offset] + text + parityFile[offset:]})
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		insert(name+", shadowing at the start", fn.Body.Lbrace+1, "\n\tlimit, side, total := 0, 0, 0\n\t_, _, _ = limit, side, total\n")
		insert(name+", a use at the end", fn.Body.Rbrace, "\n\t_ = total\n")
	}
	for _, r := range [][2]string{
		{"total := Sum", "totals := Sum"},
		{"for i, v := range", "for i, w := range"},
		{"case Shape:", "case Shape, nil:"},
		{"sum += v", "sum += v + limit"},
		{"l.Push(total)", "l.Push(total + 1)"},
		{"func(limit int)", "func(lim int)"},
		{"var l List[int]", "var m List[int]"},
		{"break loop", "continue loop"},
		{"return s.side * s.side", "return s.side"},
	} {
		if strings.Count(parityFile, r[0]) != 1 {
			t.Fatalf("%q is not in the file once", r[0])
		}
		edits = append(edits, textEdit{r[0] + " to " + r[1], strings.Replace(parityFile, r[0], r[1], 1)})
	}
	return edits
}

// identifierOffsets returns where each identifier of src starts.
func identifierOffsets(t *testing.T, src string) []int {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "a.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	var offsets []int
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			offsets = append(offsets, fset.Position(id.Pos()).Offset)
		}
		return true
	})
	return offsets
}

// declaredAt names what the identifier at offset of path refers to in cp:
// where it is declared, in the content current gives for cp's, or which object
// outside the unit it is. ok is false if current has no such place.
func declaredAt(cp *CheckedPackage, path string, offset int, current func(string, int, int) (int, int, bool)) (string, bool) {
	var id *ast.Ident
	for _, f := range cp.files {
		tf := cp.fset.File(f.Package)
		if tf.Name() != path {
			continue
		}
		pos := tf.Pos(offset)
		ast.Inspect(f, func(n ast.Node) bool {
			if i, ok := n.(*ast.Ident); ok && i.Pos() <= pos && pos < i.End() {
				id = i
			}
			return true
		})
	}
	if id == nil {
		return "no identifier", true
	}
	obj := cp.info.ObjectOf(id)
	switch {
	case obj == nil:
		return id.Name + ": nothing", true
	case obj.Pkg() == nil:
		return "predeclared " + obj.Name(), true
	case obj.Pkg() != cp.pkg:
		return obj.Pkg().Path() + "." + obj.Name(), true
	}
	tf := cp.fset.File(obj.Pos())
	at := tf.Offset(obj.Pos())
	from, _, ok := current(tf.Name(), at, at+len(obj.Name()))
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s declared at %s:%d", obj.Name(), filepath.Base(tf.Name()), from), true
}

// TestEngine_Earlier_AgreesWithAFreshCheck asserts that, after an edit in any
// function of a file, the last check says about each of its identifiers what a
// check of the edited file says, where it says anything.
func TestEngine_Earlier_AgreesWithAFreshCheck(t *testing.T) {
	ctx := context.Background()
	e, ov, _, root := newEarlyEngine(t, Options{})
	a := filepath.Join(root, earlyAName)
	openText(ov, filepath.Join(root, earlyBName), "package p\n")
	openText(ov, filepath.Join(root, earlyTName), "package p\n")
	unmoved := func(_ string, start, end int) (int, int, bool) { return start, end, true }

	for _, edit := range parityEdits(t) {
		t.Run(edit.name, func(t *testing.T) {
			openText(ov, a, parityFile)
			if _, err := e.Get(ctx, a); err != nil {
				t.Fatalf("Get: %v", err)
			}
			openText(ov, a, edit.text)

			offsets := identifierOffsets(t, edit.text)
			answered := make(map[int]string)
			for _, offset := range offsets {
				earlier, ok := e.Earlier(a, []byte(edit.text), offset)
				if !ok {
					continue
				}
				if got, ok := declaredAt(earlier.Package, a, earlier.Offset, earlier.CurrentRange); ok {
					answered[offset] = got
				}
			}
			// What is in the other functions and ahead of the change.
			if len(answered) <= len(offsets)/2 {
				t.Errorf("%d of %d identifiers answered, want most", len(answered), len(offsets))
			}

			fresh, err := e.Get(ctx, a)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			for offset, got := range answered {
				want, _ := declaredAt(fresh, a, offset, unmoved)
				if got != want {
					t.Errorf("at %d (%q): the last check says %q, a fresh one %q", offset, edit.text[offset:min(offset+16, len(edit.text))], got, want)
				}
			}
		})
	}
}
