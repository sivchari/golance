package server

import (
	"path/filepath"
	"testing"
)

// quietModule holds renames of methods: those that concern only the packages
// spelling them, and those that look as if they did and break another.
var quietModule = map[string]string{
	"go.mod": "module example.com/quiet\n\ngo 1.25\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./_dep\n",

	// A dependency, which a rename cannot edit.
	"_dep/go.mod": "module example.com/dep\n\ngo 1.25\n",
	"_dep/dep.go": `package dep

// Run requires a method through an interface it does not name.
func Run(x interface{ Stop() }) { x.Stop() }

type U struct{}

func (U) Found() {}

type Fields struct{ Kept int }
`,

	// Only constrains its elements without the alias's type showing it.
	"_dep/generic/generic.go": "package generic\n\ntype Only[E interface{ Own() }] = []E\n",

	"lib/lib.go": `package lib

type T struct{}

func (T) «lookup»Lookup() {}

func (T) «stop»Stop() {}

func (T) «errorm»Error() string { return "" }

func (T) «size»Len() int { return 0 }

func (T) Less(i, j int) bool { return false }

func (T) Swap(i, j int) {}

func (T) «run»Go() {}

func (T) «hide»Seen() {}

type F struct{}

func (F) «fields»Own() {}

type I interface{ Go() }
`,
	// Spells the method, and is all a quiet rename has to read.
	"use/use.go": `package use

import "example.com/quiet/lib"

var _ = lib.T.Lookup

func F(t lib.T) {
	t.Lookup()
	f := t.Lookup
	f()
	t.Seen()
}
`,
	// Each of these breaks without spelling what it relies on.
	// The dependency's interface arrives through a package that knows nothing
	// of lib.
	"holder/holder.go":   "package holder\n\nimport \"example.com/dep\"\n\nvar Run = dep.Run\n",
	"stopped/stopped.go": "package stopped\n\nimport (\n\t\"example.com/quiet/holder\"\n\t\"example.com/quiet/lib\"\n)\n\nfunc F() { holder.Run(lib.T{}) }\n",
	"only/only.go":       "package only\n\nimport (\n\t\"example.com/dep/generic\"\n\t\"example.com/quiet/lib\"\n)\n\nvar _ generic.Only[lib.F]\n",
	"failed/failed.go":   "package failed\n\nimport \"example.com/quiet/lib\"\n\nvar _ error = lib.T{}\n",
	"sorted/sorted.go":   "package sorted\n\nimport (\n\t\"sort\"\n\n\t\"example.com/quiet/lib\"\n)\n\nfunc F() { sort.Sort(lib.T{}) }\n",
	"gone/gone.go":       "package gone\n\nimport \"example.com/quiet/lib\"\n\nvar _ lib.I = lib.T{}\n",

	// Under the new name the method would shadow the one selected here, deeper
	// down, though nothing here spells the old name.
	"deeper/deeper.go": `package deeper

import "example.com/quiet/lib"

type U struct{}

func (U) Taken() {}

type V struct{ U }

type Y struct {
	lib.T
	V
}

func F(y Y) { y.Taken() }
`,

	// A dependency's type brings a method of the new name, which no source of
	// the workspace spells.
	"clash/clash.go": `package clash

import "example.com/dep"

type T struct{}

func (T) «clash»Lookup() {}

type X struct {
	T
	dep.U
}

func F(x X) { x.Lookup() }
`,
	// And a field, on the method's own type.
	"field/field.go": `package field

import "example.com/dep"

type T dep.Fields

func (T) «ownfield»Get() {}
`,
}

func TestRename_QuietMethod(t *testing.T) {
	module, marks := renameMarks(quietModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label, newName string
		refused        string
		edits          int
	}{
		// The declaration, use's three selections and the method expression.
		{label: "lookup", newName: "Fetch", edits: 4},
		{label: "stop", newName: "Halt", refused: "no longer assignable"},
		{label: "fields", newName: "Mine", refused: "Own"},
		{label: "errorm", newName: "Message", refused: "interface error"},
		{label: "size", newName: "Size", refused: "interface Interface"},
		{label: "run", newName: "Sprint", refused: "interface I"},
		{label: "hide", newName: "seen", refused: "unexported"},
		{label: "lookup", newName: "Taken", refused: "change what"},
		{label: "clash", newName: "Found", refused: "Found"},
		{label: "ownfield", newName: "Kept", refused: "Kept"},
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
			vetAll(t, applyRename(t, root, edit), "./...", []string{"linux"})
		})
	}
}
