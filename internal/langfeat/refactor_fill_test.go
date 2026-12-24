package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

func TestRefactorings_FillStruct(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "every kind of field",
			kind: langfeat.KindFillStruct, title: "Fill T",
			files: one(`package p

import "io"

type N int

type E struct{ a int }

type T struct {
	B   bool
	I   N
	S   string
	P   *E
	Sl  []io.Reader
	M   map[string]E
	C   chan<- int
	F   func(int) (string, error)
	Ifc io.Writer
	Arr [2]*int
	Pi  *int
	E
}

func f() T {
	return T{‸}
}
`),
			want: map[string]string{"p/p.go": `package p

import "io"

type N int

type E struct{ a int }

type T struct {
	B   bool
	I   N
	S   string
	P   *E
	Sl  []io.Reader
	M   map[string]E
	C   chan<- int
	F   func(int) (string, error)
	Ifc io.Writer
	Arr [2]*int
	Pi  *int
	E
}

func f() T {
	return T{
		B:   false,
		I:   0,
		S:   "",
		P:   &E{},
		Sl:  []io.Reader{},
		M:   map[string]E{},
		C:   make(chan int),
		F:   func(int) (string, error) { panic("TODO") },
		Ifc: nil,
		Arr: [2]*int{},
		Pi:  new(int),
		E:   E{},
	}
}
`},
		},
		{
			name: "keeps set fields and uses variables named alike",
			kind: langfeat.KindFillStruct,
			files: one(`package p

type T struct {
	Name string
	Age  int
	Tags []string
}

func f(name string) T {
	age := "not an int"
	_ = age
	return T{Tags: nil‸}
}
`),
			contains: map[string][]string{"p/p.go": {"Tags: nil,", "Name: name,", "Age:  0,"}},
		},
		{
			name: "multi-line literal without trailing comment trouble",
			kind: langfeat.KindFillStruct,
			files: one(`package p

type T struct{ A, B int }

var v = T{
	A: 1, // first
	‸
}
`),
			contains: map[string][]string{"p/p.go": {"A: 1, // first", "B: 0,"}},
		},
		{
			name: "imports the package a field type needs",
			kind: langfeat.KindFillStruct,
			files: map[string]string{
				"q/q.go": "package q\n\nimport \"bytes\"\n\ntype T struct {\n\tBuf *bytes.Buffer\n\thidden int\n}\n",
				"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar v = q.T{‸}\n",
			},
			contains: map[string][]string{"p/p.go": {`"bytes"`, "Buf: &bytes.Buffer{},"}},
		},
		{
			name: "complete literal",
			kind: langfeat.KindFillStruct, absent: true,
			files: one("package p\n\ntype T struct{ A int }\n\nvar v = T{A: 1‸}\n"),
		},
		{
			name: "unkeyed literal",
			kind: langfeat.KindFillStruct, absent: true,
			files: one("package p\n\ntype T struct{ A, B int }\n\nvar v = T{1, 2‸}\n"),
		},
	})
}

func TestRefactorings_FillSwitch(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "constants, one per value",
			kind: langfeat.KindFillSwitch, title: "Add cases for Color",
			files: one(`package p

type Color int

const (
	Red Color = iota
	Green
	Blue
	Crimson = Red
)

func f(c Color) {
	switch c‸ {
	case Green:
	}
}
`),
			want: map[string]string{"p/p.go": `package p

import "fmt"

type Color int

const (
	Red Color = iota
	Green
	Blue
	Crimson = Red
)

func f(c Color) {
	switch c {
	case Green:
	case Blue:
	case Crimson:
	default:
		panic(fmt.Sprintf("unexpected p.Color: %#v", c))
	}
}
`},
		},
		{
			// The symbolic variable is unused until the default case uses it.
			name: "type switch", broken: true,
			kind: langfeat.KindFillSwitch, title: "Add cases for Shape",
			files: one(`package p

type Shape interface{ Area() int }

type Square struct{}

func (Square) Area() int { return 1 }

type Circle struct{}

func (*Circle) Area() int { return 3 }

func f(s Shape) {
	switch s := s.(type) {‸
	}
}
`),
			contains: map[string][]string{"p/p.go": {"case *Circle:", "case Square:", `panic(fmt.Sprintf("unexpected p.Shape: %#v", s))`}},
		},
		{
			name:     "call tag is not re-evaluated",
			kind:     langfeat.KindFillSwitch,
			files:    one("package p\n\ntype K int\n\nconst A K = 1\n\nfunc k() K { return A }\n\nfunc f() {\n\tswitch k() {‸}\n}\n"),
			contains: map[string][]string{"p/p.go": {"case A:", `panic("unexpected p.K")`}},
		},
		{
			name: "default already present",
			kind: langfeat.KindFillSwitch, absent: true,
			files: one("package p\n\ntype K int\n\nconst A K = 1\n\nfunc f(k K) {\n\tswitch k‸ {\n\tdefault:\n\t}\n}\n"),
		},
	})
}

func TestRefactorings_QuickFixes(t *testing.T) {
	runActionCases(t, []actionCase{
		{
			name: "missing return values", broken: true,
			kind: langfeat.KindQuickFix, title: "Fill in return values",
			files:    one("package p\n\ntype T struct{}\n\nfunc f(n int) (T, int, error) {\n\treturn n‸\n}\n"),
			contains: map[string][]string{"p/p.go": {"return T{}, n, nil"}},
		},
		{
			name: "missing return values uses err", broken: true,
			kind: langfeat.KindQuickFix, title: "Fill in return values",
			files:    one("package p\n\nfunc g() error { return nil }\n\nfunc f() (string, error) {\n\terr := g()\n\tif err != nil {\n\t\treturn‸\n\t}\n\treturn \"\", nil\n}\n"),
			contains: map[string][]string{"p/p.go": {`return "", err`}},
		},
		{
			name: "return values where none are wanted", broken: true,
			kind: langfeat.KindQuickFix, title: "Delete return values",
			files:    one("package p\n\nfunc g() int { return 1 }\n\nfunc f() {\n\treturn g()‸\n}\n"),
			contains: map[string][]string{"p/p.go": {"\tg()\n\treturn\n"}},
		},
		{
			name: "no new variables", broken: true,
			kind: langfeat.KindQuickFix, title: "Change ':=' to '='",
			files:    one("package p\n\nfunc f() {\n\ta := 1\n\ta :=‸ 2\n\t_ = a\n}\n"),
			contains: map[string][]string{"p/p.go": {"\ta = 2\n"}},
		},
		{
			name: "too few variables", broken: true,
			kind: langfeat.KindQuickFix, title: "Add missing blank variables",
			files:    one("package p\n\nfunc g() (int, int, error) { return 0, 0, nil }\n\nfunc f() {\n\ta := g()‸\n\t_ = a\n}\n"),
			contains: map[string][]string{"p/p.go": {"a, _, _ := g()"}},
		},
		{
			name: "too many blank variables", broken: true,
			kind: langfeat.KindQuickFix, title: "Remove extra blank variables",
			files:    one("package p\n\nfunc g() int { return 0 }\n\nfunc f() {\n\ta, _ := g()‸\n\t_ = a\n}\n"),
			contains: map[string][]string{"p/p.go": {"a := g()"}},
		},
		{
			name: "remove unused variable", broken: true,
			kind: langfeat.KindQuickFix, title: "Remove variable x",
			files: one("package p\n\nfunc f() {\n\tx‸ := 1\n\t_ = 2\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc f() {\n\t_ = 2\n}\n"},
		},
		{
			name: "unused variable assigned again", broken: true,
			kind: langfeat.KindQuickFix, title: "Remove unused variable x",
			files: one("package p\n\nfunc g() (int, error) { return 0, nil }\n\nfunc f() error {\n\tx‸ := 1\n\tx = 2\n\tx, err := g()\n\treturn err\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc g() (int, error) { return 0, nil }\n\nfunc f() error {\n\t_ = 1\n\t_ = 2\n\t_, err := g()\n\treturn err\n}\n"},
		},
		{
			name: "unused range variable assigned again", broken: true,
			kind: langfeat.KindQuickFix, title: "Remove unused variable i",
			files: one("package p\n\nfunc f(s []int) {\n\tfor i‸ := range s {\n\t\ti = 0\n\t}\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc f(s []int) {\n\tfor _ = range s {\n\t\t_ = 0\n\t}\n}\n"},
		},
		{
			name: "unused type switch variable", broken: true,
			kind: langfeat.KindQuickFix, title: "Remove unused variable x",
			files: one("package p\n\nfunc f(v any) {\n\tswitch x‸ := v.(type) {\n\tcase int:\n\t}\n}\n"),
			want:  map[string]string{"p/p.go": "package p\n\nfunc f(v any) {\n\tswitch v.(type) {\n\tcase int:\n\t}\n}\n"},
		},
		{
			name: "create variable", broken: true,
			kind: langfeat.KindQuickFix, title: "Create variable count",
			files:    one("package p\n\nfunc g(n int) {}\n\nfunc f() {\n\tif true {\n\t\tg(coun‸t)\n\t}\n\tg(count)\n}\n"),
			contains: map[string][]string{"p/p.go": {"\tcount := 0\n\tif true {"}},
		},
		{
			name: "create variable by defining", broken: true,
			kind: langfeat.KindQuickFix, title: "Create variable x",
			files:    one("package p\n\nfunc f() {\n\tx‸ = 1\n\t_ = x\n}\n"),
			contains: map[string][]string{"p/p.go": {"x := 1"}},
		},
		{
			name: "create variable of a named type", broken: true,
			kind: langfeat.KindQuickFix, title: "Create variable v",
			files:    one("package p\n\nimport \"bytes\"\n\nfunc g(*bytes.Buffer) {}\n\nfunc f() {\n\tg(v‸)\n}\n"),
			contains: map[string][]string{"p/p.go": {"var v *bytes.Buffer\n"}},
		},
		{
			name: "create function", broken: true,
			kind: langfeat.KindQuickFix, title: "Create function total",
			files:    one("package p\n\ntype Item struct{ n int }\n\nfunc f(items []Item, scale float64) string {\n\tvar s string = tota‸l(items, scale, 1)\n\treturn s\n}\n"),
			contains: map[string][]string{"p/p.go": {"func total(items []Item, scale float64, i int) string {\n\tpanic(\"unimplemented\")\n}"}},
		},
		{
			name: "declare a missing method", broken: true,
			kind: langfeat.KindQuickFix, title: "Declare missing method T.Add",
			files:    one("package p\n\ntype T struct{}\n\nfunc f(t *T) int {\n\treturn t.Ad‸d(1, \"x\")\n}\n"),
			contains: map[string][]string{"p/p.go": {"func (t *T) Add(i int, s string) int {"}},
		},
		{
			name: "stub interface methods", broken: true,
			kind: langfeat.KindQuickFix, title: "Declare missing methods of io.ReadWriter",
			files:    one("package p\n\nimport \"io\"\n\ntype T struct{}\n\nfunc (x *T) Read(b []byte) (int, error) { return 0, nil }\n\nvar _ io.ReadWriter = &T{‸}\n"),
			contains: map[string][]string{"p/p.go": {"// Write implements io.ReadWriter.\nfunc (x *T) Write(p []byte) (n int, err error) {"}},
		},
		{
			name: "stub for a value in another file, variadic and imports", broken: true,
			kind: langfeat.KindQuickFix, title: "Declare missing methods of q.Logger",
			files: map[string]string{
				"q/q.go":    "package q\n\nimport \"time\"\n\ntype Logger interface {\n\tLog(at time.Time, args ...any)\n}\n\nfunc Use(Logger) {}\n",
				"p/p.go":    "package p\n\nimport \"example.com/m/q\"\n\nfunc f() {\n\tq.Use(Null{‸})\n}\n",
				"p/null.go": "package p\n\n// Null discards.\ntype Null struct{}\n",
			},
			contains: map[string][]string{"p/null.go": {`import "time"`, "func (n Null) Log(at time.Time, args ...any) {"}},
		},
		{
			name: "no stub when a method has the wrong signature", broken: true,
			kind: langfeat.KindQuickFix, absent: true,
			files: one("package p\n\nimport \"io\"\n\ntype T struct{}\n\nfunc (T) Read() {}\n\nvar _ io.Reader = T{‸}\n"),
		},
	})
}
