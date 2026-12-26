package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

const hoverNotesSource = `package hover

import "unsafe"

type Padded struct {
	A bool
	B int64
	C bool
}

type Flagged struct {
	_ [0]func()
	A bool
	B int64
}

type Large struct{ B [40000]byte }

type Looped struct{ Next *Looped }

type Cyclic struct{ Self Cyclic }

type Anonymous = interface{ M() }

func notes(n int) {
	// alone is declared alone.
	alone := 1
	// pair is not.
	first, second := 1, 2
	third := 3 // trailing third
	fourth := 4
	// apart is kept apart.

	apart := 5
	_ = unsafe.Sizeof(alone)
	_ = append([]int(nil), first, second, third, fourth, apart)
	_ = len("text")
	func() {}()
}
`

func TestHover_Notes(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackageOverlay(t, reader, "hover", "notes.go", hoverNotesSource)
	text := []byte(hoverNotesSource)
	for _, tt := range []struct {
		name, find      string
		wantNote, wantD string
	}{
		{name: "wasted space", find: "type Padded", wantNote: "size=24 (0x18) (58% wasted)"},
		{name: "zero-length array marks a layout", find: "type Flagged", wantNote: "size=16 (0x10)"},
		{name: "size class", find: "type Large", wantNote: "size=40000 (0x9c40), class=40960 (0xa000)"},
		{name: "a type pointing at itself", find: "type Looped", wantNote: "size=8"},
		{name: "a type holding itself", find: "type Cyclic"},
		{name: "comment above a lone variable", find: "\talone", wantD: "alone is declared alone.\n"},
		{name: "comment above several variables", find: "\tfirst"},
		{name: "comment trailing the statement before", find: "\tfourth"},
		{name: "comment a blank line away", find: "\tapart"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			offset := mustIndex(t, text, tt.find)
			offset += len(tt.find) - 1
			info, err := langfeat.Hover(cp, path, offset)
			if err != nil {
				t.Fatalf("Hover: %v", err)
			}
			if info == nil {
				t.Fatal("Hover returned nil, want a result")
			}
			if info.Note != tt.wantNote {
				t.Errorf("Note = %q, want %q", info.Note, tt.wantNote)
			}
			if info.Doc != tt.wantD {
				t.Errorf("Doc = %q, want %q", info.Doc, tt.wantD)
			}
		})
	}
}

func TestHover_SizesFollowTheArch(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackageOverlay(t, reader, "hover", "notes.go", hoverNotesSource)
	text := []byte(hoverNotesSource)
	for _, tt := range []struct{ goarch, wantNote string }{
		{"386", "size=4, class=8"}, // allocated as 8
		{"amd64", "size=8"},
	} {
		t.Run(tt.goarch, func(t *testing.T) {
			info, err := langfeat.Hover(cp, path, mustIndex(t, text, "type Looped")+len("type "), langfeat.WithArch(tt.goarch))
			if err != nil || info == nil {
				t.Fatalf("Hover = %v, %v", info, err)
			}
			if info.Note != tt.wantNote {
				t.Errorf("Note = %q, want %q", info.Note, tt.wantNote)
			}
		})
	}
}

func TestSignatureHelp_Where(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackageOverlay(t, reader, "hover", "notes.go", hoverNotesSource)
	text := []byte(hoverNotesSource)
	for _, tt := range []struct {
		name, find string
		at         int // bytes past the start of find
		wantLabel  string
	}{
		{name: "builtin", find: "append([]int(nil)", at: len("append("), wantLabel: "append(slice []Type, elems ...Type) []Type"},
		{name: "unsafe", find: "unsafe.Sizeof(alone)", at: len("unsafe.Sizeof("), wantLabel: "Sizeof(x ArbitraryType) uintptr"},
		{name: "on the function's name", find: "len(\"text\")", at: 1},
		{name: "in a string literal", find: "\"text\")", at: 2},
		{name: "function literal call", find: "func() {}()", at: len("func() {}("), wantLabel: "func()"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := langfeat.SignatureHelp(cp, path, mustIndex(t, text, tt.find)+tt.at)
			if err != nil {
				t.Fatalf("SignatureHelp: %v", err)
			}
			label := ""
			if got != nil {
				label = got.Label
			}
			if label != tt.wantLabel {
				t.Errorf("Label = %q, want %q", label, tt.wantLabel)
			}
		})
	}
}
