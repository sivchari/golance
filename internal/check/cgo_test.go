package check

import (
	"context"
	"go/token"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// cgoUsage is code that builds, using what C's types become without cgo
// preprocessing in the ways cgo wrappers commonly do.
const cgoUsage = `package cgows

/*
#include <stdlib.h>
#define BUSY 7
struct stat_t { int size; };
*/
import "C"

import "unsafe"

// Code is a fixture type.
type Code C.int

// Stat is a fixture type.
type Stat C.struct_stat_t

// Embed is a fixture type.
type Embed struct {
	C.struct_stat_t
	Name string
}

// Fixture values.
const (
	OK   Code = 0
	Busy Code = C.BUSY
)

// Failed is a fixture value.
var Failed = Code(5)

var table = map[Code]string{OK: "ok", 2: "two"}

// String is a fixture method.
func (c Code) String() string { return table[c] }

// Use is a fixture function.
func Use(c Code, s *Stat, e Embed, i int) (Code, int) {
	if c == 0 || c != OK || c > Code(i) {
		c++
		c += 2
		c = c | 4
		c = c << 1
	}
	switch c {
	case 1, Busy:
		return 0, int(c)
	}
	var list [8]byte
	_ = list[c]
	s.size = 1
	v := Stat{size: 2}
	_ = v.size
	_ = e.size
	take(3)
	p := C.CString(e.Name)
	defer C.free(unsafe.Pointer(p))
	return c + 1, int(s.size)
}

func take(Code) {}
`

// cgoMistakes is a cgo file with mistakes of its own.
const cgoMistakes = `package cgows

import "C"

import "example.com/nope"

// Mistakes is a fixture function.
func Mistakes() {
	undefinedName()
	take(1, 2)
	var s string = 1
	_ = s
	unused := 1
	var e Embed
	_ = e.name
	var g struct{ Name string }
	_ = g.Nmme
	nope.X()
}
`

// TestDiagnostics_CgoUsageHasNone pins that code using cgo, which builds,
// is not reported: neither as failing to import "C" nor for what follows
// from C's types being invalid here, in the cgo file, beside it, or in a
// package importing it.
func TestDiagnostics_CgoUsageHasNone(t *testing.T) {
	e, reader, root := newCgoEngine(t, map[string]string{
		"cgo.go":   cgoUsage,
		"plain.go": "package cgows\n\n// Compare is a fixture function.\nfunc Compare(c Code) bool { return c > 10 && Failed == 5 }\n",
		"other/other.go": "package other\n\nimport \"example.com/cgows\"\n\n// V is a fixture value.\nvar V = cgows.Code(7)\n\n" +
			"// F is a fixture function.\nfunc F(s *cgows.Stat) bool {\n\ts.size = 0\n\treturn V == 1 || V > cgows.OK+1\n}\n",
	})

	for _, file := range []string{"cgo.go", "plain.go", "other/other.go"} {
		cp, err := e.Get(context.Background(), filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatalf("Get(%s): %v", file, err)
		}
		for _, d := range Diagnostics(cp, reader) {
			t.Errorf("%s: unexpected diagnostic at %d:%d: %s", file, d.StartLine+1, d.StartCol+1, d.Message)
		}
	}
}

// TestDiagnostics_CgoFileKeepsRealErrors pins that mistakes in a cgo file
// that do not depend on C's types are still reported.
func TestDiagnostics_CgoFileKeepsRealErrors(t *testing.T) {
	e, reader, root := newCgoEngine(t, map[string]string{"cgo.go": cgoUsage, "mistakes.go": cgoMistakes})

	cp, err := e.Get(context.Background(), filepath.Join(root, "mistakes.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	diags := Diagnostics(cp, reader)
	want := []string{
		"could not import example.com/nope",
		"undefined: undefinedName",
		"too many arguments in call to take",
		"as string value",
		"declared and not used: unused",
		"e.name undefined",
		"g.Nmme undefined",
	}
	if len(diags) != len(want) {
		t.Errorf("got %d diagnostics, want %d: %+v", len(diags), len(want), diags)
	}
	for _, sub := range want {
		found := false
		for _, d := range diags {
			found = found || strings.Contains(d.Message, sub)
		}
		if !found {
			t.Errorf("no diagnostic contains %q", sub)
		}
	}
}

// newCgoEngine writes files into a fresh module with cgo enabled and returns
// an Engine over it, with its reader and root directory.
func newCgoEngine(t *testing.T, files map[string]string) (*Engine, *overlay.Overlay, string) {
	t.Helper()
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	files["go.mod"] = "module example.com/cgows\n\ngo 1.26\n"
	for name, src := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root, Offline: true}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	reader := overlay.New()
	meta := depcheck.NewGraphMetadataSource(snap)
	exports := depexport.NewCache(nil, meta, depcheck.NewProvider(meta, depcheck.Options{}), depexport.Options{})
	fset, cache := token.NewFileSet(), typecheck.NewCache()
	e := New(NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(fset, nil, exports, cache)
	}, Options{})
	t.Cleanup(func() { e.Stop() })
	return e, reader, root
}

// valuesOfC are modules that build and that go/types cannot type without cgo
// preprocessing. Each is checked alone: go/types reports an error about an
// operand without a type only when it is the first one of a package.
var valuesOfC = map[string]map[string]string{
	"conversions of C structs": {"cgo.go": `package cgows

/*
struct handle { void *data; };
*/
import "C"

import "unsafe"

type handle = struct{ data unsafe.Pointer }

type named struct{ data unsafe.Pointer }

func take(handle) {}

// Convert is a fixture function.
func Convert(ch chan handle) handle {
	n := named(C.struct_handle{})
	p := (*named)(&C.struct_handle{})
	var h handle = C.struct_handle{}
	take(C.struct_handle{})
	_ = []handle{C.struct_handle{}}
	_ = map[handle]int{C.struct_handle{}: 1}
	_ = h == C.struct_handle{}
	ch <- C.struct_handle{}
	_ = C.struct_handle(n)
	_ = p
	return C.struct_handle{}
}
`},
	"enums and unions": {"cgo.go": `package cgows

/*
enum color { RED, GREEN };
union number { int i; float f; };
*/
import "C"

// Color is a fixture type.
type Color C.enum_color

// Red is a fixture value.
const Red Color = C.RED

// Use is a fixture function.
func Use(c Color) (int, [4]byte) {
	e := C.enum_color(C.GREEN)
	var u C.union_number
	var raw [4]byte = C.union_number{}
	switch c {
	case Red, C.GREEN:
		c++
	}
	return int(e) + int(c) + len(u), raw
}
`},
	"fields of function results": {"cgo.go": `package cgows

/*
struct point { int x; int y; };
static struct point make_point(void) { struct point p = {1, 2}; return p; }
static struct point *point_ptr(void) { static struct point p; return &p; }
static const char *name(void) { return "n"; }
*/
import "C"

// Use is a fixture function.
func Use() (int, string) {
	p := C.make_point()
	q := C.point_ptr()
	q.x = 3
	s := C.GoString(C.name())
	return int(p.x) + int(C.make_point().y) + int(q.x), s
}
`},
	"callbacks": {"cgo.go": `package cgows

/*
typedef void (*callback_t)(int);
static inline void run(callback_t cb) { cb(1); }
extern void goCallback(int);
*/
import "C"

var last int

//export goCallback
func goCallback(n C.int) { last = int(n) }

// Register is a fixture function.
func Register() int {
	C.run(C.callback_t(C.goCallback))
	return last
}
`},
	"C arrays": {"cgo.go": `package cgows

/*
#define SIZE 4
int table[SIZE];
struct frame { unsigned char body[SIZE]; };
*/
import "C"

// Use is a fixture function.
func Use(f C.struct_frame) (int, [4]byte) {
	var buf [C.SIZE]byte
	var fixed [4]byte = buf
	total := 0
	for i, v := range C.table {
		total += i + int(v)
	}
	s := C.table[:]
	for _, b := range f.body {
		total += int(b)
	}
	return total + len(buf) + len(s) + len(f.body), fixed
}
`},
	"errno": {"cgo.go": `package cgows

/*
#include <errno.h>
static int fail(void) { errno = EINVAL; return -1; }
static void touch(void) {}
*/
import "C"

import (
	"errors"
	"syscall"
)

// Use is a fixture function.
func Use() error {
	n, err := C.fail()
	if n < 0 && err != nil {
		return err
	}
	if _, err := C.touch(); errors.Is(err, syscall.EINVAL) {
		return err
	}
	var errno syscall.Errno
	if _, err = C.fail(); errors.As(err, &errno) {
		return errno
	}
	return err
}
`},
	"a dependent without C": {
		"bind/bind.go": `package bind

/*
struct handle { void *Data; };
*/
import "C"

// Make is a fixture function.
func Make() C.struct_handle { return C.struct_handle{} }
`,
		"use.go": `package cgows

import (
	"unsafe"

	"example.com/cgows/bind"
)

type handle = struct{ Data unsafe.Pointer }

// V is a fixture value.
var V handle = bind.Make()
`,
	},
}

// TestDiagnostics_ValuesOfC pins that nothing is reported for code that builds
// only because of what cgo gives C's values.
func TestDiagnostics_ValuesOfC(t *testing.T) {
	for name, module := range valuesOfC {
		t.Run(name, func(t *testing.T) {
			e, reader, root := newCgoEngine(t, maps.Clone(module))
			build := exec.Command("go", "build", "./...")
			build.Dir = root
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("the module does not build: %v\n%s", err, out)
			}
			for file := range module {
				cp, err := e.Get(context.Background(), filepath.Join(root, filepath.FromSlash(file)))
				if err != nil {
					t.Fatalf("Get(%s): %v", file, err)
				}
				for _, d := range Diagnostics(cp, reader) {
					t.Errorf("%s: unexpected diagnostic at %d:%d: %s", file, d.StartLine+1, d.StartCol+1, d.Message)
				}
			}
		})
	}
}

// TestDiagnostics_ValuesOfCKeepRealErrors pins that mistakes beside values
// of C are still reported.
func TestDiagnostics_ValuesOfCKeepRealErrors(t *testing.T) {
	files := maps.Clone(valuesOfC["conversions of C structs"])
	files["mistakes.go"] = `package cgows

// Mistakes is a fixture function.
func Mistakes() {
	var n int = "one"
	undefinedName()
	take()
	var h handle
	h.nope = 1
	_ = n
	unused := 1
}
`
	e, reader, root := newCgoEngine(t, files)
	cp, err := e.Get(context.Background(), filepath.Join(root, "mistakes.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	diags := Diagnostics(cp, reader)
	want := []string{
		"as int value",
		"undefined: undefinedName",
		"not enough arguments in call to take",
		"h.nope undefined",
		"declared and not used: unused",
	}
	if len(diags) != len(want) {
		t.Errorf("got %d diagnostics, want %d: %+v", len(diags), len(want), diags)
	}
	for _, sub := range want {
		if !slices.ContainsFunc(diags, func(d Diag) bool { return strings.Contains(d.Message, sub) }) {
			t.Errorf("no diagnostic contains %q", sub)
		}
	}
}
