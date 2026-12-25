package server

import (
	"path/filepath"
	"testing"
)

// cgoModule holds renames next to C values, which golance cannot type: it does
// not run cgo.
var cgoModule = map[string]string{
	"go.mod": "module example.com/cg\n\ngo 1.25\n",

	"lib/lib.go": `package lib

import "unsafe"

// Each of the first four has the fields of a C struct.
type Pair struct{ «conv»Lima unsafe.Pointer }

type Out struct{ «out»Papa unsafe.Pointer }

type Anon = struct{ «assign»Quebec unsafe.Pointer }

type Same = struct{ «same»Tango unsafe.Pointer }

type T struct {
	«free»Mike    int
	«hidden»Nova  int
	«via»Oscar    int
	«typed»Yankee int
}

func (T) «generic»Tag() int { return 0 }

type Tagger interface{ Tag() int }

// Only the slice's element is asked to be a Tagger, by inference alone.
func Tagged[A any, S Tagger](_ A, s []S) int { return s[0].Tag() }

func (T) «method»Sum() int { return 0 }

func «func»Use() int { return 1 }
`,

	"bycgo/handle.h": `struct handle { void *Lima; };
struct other { void *Papa; };
struct third { void *Quebec; };
struct fourth { void *Tango; };
static int twice(int x) { return x * 2; }
`,
	// The package compiles, although golance cannot check its conversions.
	"bycgo/bycgo.go": `package bycgo

// #include <stdlib.h>
// #include "handle.h"
import "C"

import (
	"unsafe"

	"example.com/cg/lib"
)

var (
	_                = lib.Pair(C.struct_handle{})
	_                = C.struct_other(lib.Out{})
	_ C.struct_third = lib.Anon{}
)

// pass infers a type argument from a C value, so golance does not know what
// it returns, nor checks what it is given.
func pass[A, B any](_ A, b B) B { return b }

// The C argument gives Same its type.
func both[T any](_, _ T) {}

func I() { both(lib.Same{}, C.struct_fourth{}) }

// Value returns a value of a C type.
func Value() C.int { return 1 }

// Handle is a C struct.
var Handle C.struct_handle

func F(t lib.T) int {
	n, err := C.twice(C.int(t.Mike + t.Sum() + lib.Use()))
	_ = err
	s := C.CString("x")
	defer C.free(unsafe.Pointer(s))
	return int(n)
}

func G(t *lib.T) int { return pass(C.int(1), t).Nova }

func H(t lib.T) int { return lib.Tagged(C.int(1), []lib.T{t}) }
`,
	// No cgo of its own, and the same blind spot.
	"via/via.go": `package via

import (
	"example.com/cg/bycgo"
	"example.com/cg/lib"
)

func pass[A, B any](_ A, b B) B { return b }

// A field of a C value has no type to infer from, so neither has the result.
func H(t *lib.T) int { return pass(bycgo.Handle.Lima, t).Oscar }

// The type of a C result is missing, but the argument is one: inference goes
// through, and the field resolves.
func I(t *lib.T) int { return pass(bycgo.Value(), t).Yankee }
`,

	// golance finds no error here at all, and renames from the open file's
	// check unless it looks.
	"cgsound/view.h": "struct view { void *kilo; };\n",
	"cgsound/cgsound.go": `package cgsound

// #include "view.h"
import "C"

import "unsafe"

type local struct {
	«dcount»count int
	«dfree»size    int
}

type view struct{ «dview»kilo unsafe.Pointer }

var _ = C.struct_view(view{})

func pass[A, B any](_ A, b B) B { return b }

func F(l *local) int {
	return pass(C.int(1), l).count + l.count + l.size
}
`,
}

func TestRename_NextToCgo(t *testing.T) {
	module, marks := renameMarks(cgoModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])
	if out, err := buildWithCgo(root); err != nil {
		t.Fatalf("the module does not build: %v\n%s", err, out)
	}

	for _, tt := range []struct {
		label, newName string
		refused        bool
		edits          int
	}{
		{label: "free", newName: "Sierra", edits: 2},
		{label: "method", newName: "Total", edits: 2},
		{label: "func", newName: "Apply", edits: 2},
		{label: "dfree", newName: "width", edits: 2},
		{label: "typed", newName: "Zulu", edits: 2},
		{label: "conv", newName: "Romeo", refused: true},
		{label: "out", newName: "Victor", refused: true},
		{label: "assign", newName: "Whisky", refused: true},
		{label: "same", newName: "Uniform", refused: true},
		{label: "hidden", newName: "Omega", refused: true},
		{label: "via", newName: "Xray", refused: true},
		// Only the inference that C stops asks T to be a Tagger.
		{label: "generic", newName: "Label", refused: true},
		{label: "dcount", newName: "total", refused: true},
		{label: "dview", newName: "gram", refused: true},
	} {
		t.Run(tt.label+"_"+tt.newName, func(t *testing.T) {
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused {
				checkRefused(t, edit, err, "cgo")
				if edit != nil {
					out, err := buildWithCgo(applyRename(t, root, edit))
					t.Logf("the accepted rename builds: %v\n%s", err == nil, out)
				}
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			if count := countCodeEdits(t, edit); count != tt.edits {
				t.Errorf("rename edits %d occurrences, want %d", count, tt.edits)
			}
			if out, err := buildWithCgo(applyRename(t, root, edit)); err != nil {
				t.Errorf("the renamed module does not build: %v\n%s", err, out)
			}
		})
	}
}
