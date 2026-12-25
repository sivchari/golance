package check

import (
	"context"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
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
