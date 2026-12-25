package server

import (
	"path/filepath"
	"testing"
)

// fieldsModule holds renames of fields: each is of a struct another package
// relies on without spelling a name, save the first of the table.
var fieldsModule = map[string]string{
	"go.mod": "module example.com/fields\n\ngo 1.25\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./_dep\n",

	// A dependency, which a rename cannot edit.
	"_dep/go.mod":             "module example.com/dep\n\ngo 1.25\n",
	"_dep/dep.go":             "package dep\n\n// After is what Oboe's struct would become.\ntype After = struct{ Tango int }\n\ntype Extra struct{ Taken int }\n\ntype Second struct{}\n\ntype Pair struct {\n\tGolf int\n\tSecond\n}\n",
	"_dep/held/held.go":       "package held\n\nvar Value struct{ Hotel int }\n",
	"_dep/generic/generic.go": "package generic\n\ntype Constrained[T ~struct{ India int }] = []T\n",

	"base/base.go": "package base\n\ntype Base struct{}\n\ntype Closing struct{}\n\nfunc (Closing) Close() {}\n",

	"lib/lib.go": `package lib

import (
	"example.com/dep"
	"example.com/fields/base"
)

type T1 struct{ «conv»Alpha int }

type T2 struct {
	«tags»Bravo int ` + "`x:\"1\"`" + `
}

type T3 struct {
	«embed»Charlie int
	base.Base
}

type T4 struct{ «anon»Delta int }

type T5 struct{ «param»Echo int }

type T6 struct{ «union»Foxtrot int }

type T7 struct {
	«dep»Golf int
	dep.Second
}

type T8 struct{ «holder»Hotel int }

type T9 struct{ «alias»India int }

type T10 struct{ «unkeyed»Juliett int }

type T11 struct {
	«shadow»Kilo int
	base.Closing
}

type T13 struct {
	«free»Mike int
	Other      int
}

type T14 struct {
	Mike  string
	Extra int
}

type T15 struct{ «after»Oboe int }
`,

	// The struct types the others convert to, none of which depends on lib.
	"mirror/mirror.go": `package mirror

import "example.com/fields/base"

type Conv struct{ Alpha int }

type Tagged struct {
	Bravo int ` + "`y:\"2\"`" + `
}

type Embedded struct {
	Charlie int
	base.Base
}

func Take(struct{ Delta int }) {}

func Param[T ~struct{ Echo int }](T) {}

// Union is what Foxtrot's struct would become.
type Union = struct{ Zulu int }

type Closer interface{ Close() }

type One struct{ Mike int }
`,
	"holder/holder.go": "package holder\n\nimport \"example.com/dep/held\"\n\nvar Value = held.Value\n",

	"byconv/byconv.go":     "package byconv\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\nfunc F(v lib.T1) mirror.Conv { return mirror.Conv(v) }\n",
	"bytags/bytags.go":     "package bytags\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\nfunc F(v lib.T2) mirror.Tagged { return mirror.Tagged(v) }\n",
	"byembed/byembed.go":   "package byembed\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\nfunc F(v lib.T3) mirror.Embedded { return mirror.Embedded(v) }\n",
	"byanon/byanon.go":     "package byanon\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\nfunc F(v lib.T4) { mirror.Take(v) }\n",
	"byparam/byparam.go":   "package byparam\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\nfunc F(v lib.T5) { mirror.Param(v) }\n",
	"byunion/byunion.go":   "package byunion\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\ntype Either interface{ lib.T6 | ~mirror.Union }\n",
	"byafter/byafter.go":   "package byafter\n\nimport (\n\t\"example.com/dep\"\n\t\"example.com/fields/lib\"\n)\n\ntype Either interface{ lib.T15 | ~dep.After }\n",
	"bydep/bydep.go":       "package bydep\n\nimport (\n\t\"example.com/dep\"\n\t\"example.com/fields/lib\"\n)\n\nfunc F(v lib.T7) dep.Pair { return dep.Pair(v) }\n",
	"byholder/byholder.go": "package byholder\n\nimport (\n\t\"example.com/fields/holder\"\n\t\"example.com/fields/lib\"\n)\n\nfunc F() lib.T8 { return lib.T8(holder.Value) }\n",
	"byalias/byalias.go":   "package byalias\n\nimport (\n\t\"example.com/dep/generic\"\n\t\"example.com/fields/lib\"\n)\n\nvar _ generic.Constrained[lib.T9]\n",
	// An unkeyed literal of another package cannot set an unexported field.
	"byunkeyed/byunkeyed.go": "package byunkeyed\n\nimport \"example.com/fields/lib\"\n\nvar _ = lib.T10{1}\n",
	// Named Close, the field would hide the method mirror.Closer requires.
	"byshadow/byshadow.go": "package byshadow\n\nimport (\n\t\"example.com/fields/lib\"\n\t\"example.com/fields/mirror\"\n)\n\nvar _ mirror.Closer = lib.T11{}\n",
	// A dependency's type brings a field of the new name, which no source of
	// the workspace spells.
	"byclash/byclash.go": "package byclash\n\nimport (\n\t\"example.com/dep\"\n\t\"example.com/fields/lib\"\n)\n\ntype Y struct {\n\tlib.T13\n\tdep.Extra\n}\n\nfunc F(y Y) int { return y.Mike }\n",

	"use/use.go": "package use\n\nimport \"example.com/fields/lib\"\n\nvar _ = lib.T13{Mike: 1}\n\nfunc F(v lib.T13) int { return v.Mike }\n",
}

func TestRename_QuietField(t *testing.T) {
	module, marks := renameMarks(fieldsModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label, newName string
		refused        string
		edits          int
	}{
		// The declaration, use's key and selection, and byclash's.
		{label: "free", newName: "Sierra", edits: 4},
		{label: "free", newName: "Taken", refused: "Taken"},
		{label: "conv", newName: "Uniform", refused: "Conv"},
		{label: "tags", newName: "Victor", refused: "Tagged"},
		{label: "embed", newName: "Whisky", refused: "Embedded"},
		{label: "anon", newName: "Xray", refused: "Delta"},
		{label: "param", newName: "Yankee", refused: "Echo"},
		{label: "union", newName: "Zulu", refused: "overlap"},
		{label: "after", newName: "Tango", refused: "overlap"},
		{label: "dep", newName: "Oscar", refused: "Pair"},
		{label: "holder", newName: "Papa", refused: "Hotel"},
		{label: "alias", newName: "Quebec", refused: "India"},
		{label: "unkeyed", newName: "juliett", refused: "unexported"},
		{label: "shadow", newName: "Close", refused: "Close"},
	} {
		t.Run(tt.label+"_"+tt.newName, func(t *testing.T) {
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused != "" {
				checkRefused(t, edit, err, tt.refused)
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			if count := countCodeEdits(t, edit); count != tt.edits {
				t.Errorf("rename edits %d occurrences, want %d", count, tt.edits)
			}
			// The other packages keep what they rely on.
			vetAll(t, applyRename(t, root, edit), "./use", []string{"linux"})
		})
	}
}

// cgoFieldsModule holds a conversion from a C struct, whose fields no Go
// source declares.
var cgoFieldsModule = map[string]string{
	"go.mod":         "module example.com/cgofields\n\ngo 1.25\n",
	"lib/lib.go":     "package lib\n\nimport \"unsafe\"\n\ntype T struct{ «cgo»Lima unsafe.Pointer }\n",
	"bycgo/handle.h": "struct handle {\n\tvoid *Lima;\n};\n",
	"bycgo/bycgo.go": "package bycgo\n\n// #include \"handle.h\"\nimport \"C\"\n\nimport \"example.com/cgofields/lib\"\n\nvar _ = lib.T(C.struct_handle{})\n",
}

// golance cannot check the conversion, so the rename has to be refused.
func TestRename_QuietFieldAndCgo(t *testing.T) {
	module, marks := renameMarks(cgoFieldsModule)
	s, paths := newIndexedServerOver(t, module)

	mark := marks["cgo"]
	edit, err := renameAt(t, s, paths[mark.file], mark.pos, "Romeo")
	checkRefused(t, edit, err, "has errors")
}
