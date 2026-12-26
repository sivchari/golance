package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// asmModule holds fields that assembly of another package reaches: go_asm.h
// has a macro for every field of every struct type a package declares,
// whichever package wrote the fields.
var asmModule = map[string]string{
	"go.mod": "module example.com/asm\n\ngo 1.25\n",

	"lib/lib.go": `package lib

type S struct{ «defined»Alpha int }

type R struct{ «alias»Beta int }

type Q struct{ «unexported»low int }

type W struct{ «literal»Gamma int }

type X struct{ «generic»Delta int }

type G[P any] struct{ «instance»Epsilon P }
`,
	"p/p.go": `package p

import "example.com/asm/lib"

type T lib.S

type A = lib.R

type V lib.Q

// U declares its own fields.
type U struct{ Gamma int }

var _ lib.W

type M lib.X

type N M

type I lib.G[int]

func Get(t *T) int

func GetA(a *A) int

func GetV(v *V) int

func GetU(u *U) int

func GetN(n *N) int

func GetI(i *I) int
`,
	"p/get_amd64.s": `#include "go_asm.h"
#include "textflag.h"

TEXT ·Get(SB),NOSPLIT,$0-16
	MOVQ $T_Alpha, AX
	RET

TEXT ·GetA(SB),NOSPLIT,$0-16
	MOVQ $A_Beta, AX
	RET

TEXT ·GetV(SB),NOSPLIT,$0-16
	MOVQ $V_low, AX
	RET

TEXT ·GetU(SB),NOSPLIT,$0-16
	MOVQ $U_Gamma, AX
	RET

TEXT ·GetN(SB),NOSPLIT,$0-16
	MOVQ $N_Delta, AX
	RET

TEXT ·GetI(SB),NOSPLIT,$0-16
	MOVQ $I_Epsilon, AX
	RET
`,
	"p/get_arm64.s": `#include "go_asm.h"
#include "textflag.h"

TEXT ·Get(SB),NOSPLIT,$0-16
	MOVD $T_Alpha, R0
	RET

TEXT ·GetA(SB),NOSPLIT,$0-16
	MOVD $A_Beta, R0
	RET

TEXT ·GetV(SB),NOSPLIT,$0-16
	MOVD $V_low, R0
	RET

TEXT ·GetU(SB),NOSPLIT,$0-16
	MOVD $U_Gamma, R0
	RET

TEXT ·GetN(SB),NOSPLIT,$0-16
	MOVD $N_Delta, R0
	RET

TEXT ·GetI(SB),NOSPLIT,$0-16
	MOVD $I_Epsilon, R0
	RET
`,
}

// buildWithCgo builds the module at root, C included.
func buildWithCgo(root string) ([]byte, error) {
	cmd := exec.Command("go", "build", "./...")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	return cmd.CombinedOutput()
}

func TestRename_FieldNamedByAssemblyElsewhere(t *testing.T) {
	module, marks := renameMarks(asmModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])
	if out, err := buildWithCgo(root); err != nil {
		t.Fatalf("the module does not build: %v\n%s", err, out)
	}

	for _, tt := range []struct {
		label, newName string
		refused        bool
	}{
		{label: "defined", newName: "Renamed", refused: true},
		{label: "alias", newName: "Renamed", refused: true},
		{label: "unexported", newName: "renamed", refused: true},
		{label: "generic", newName: "Renamed", refused: true},
		{label: "instance", newName: "Renamed", refused: true},
		// p's U_Gamma is its own field.
		{label: "literal", newName: "Renamed"},
	} {
		t.Run(tt.label, func(t *testing.T) {
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused {
				checkRefused(t, edit, err, ".s refers to it by name")
				if edit != nil {
					out, err := buildWithCgo(applyRename(t, root, edit))
					t.Logf("the accepted rename builds: %v\n%s", err == nil, out)
				}
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			if out, err := buildWithCgo(applyRename(t, root, edit)); err != nil {
				t.Errorf("the renamed module does not build: %v\n%s", err, out)
			}
		})
	}
}
