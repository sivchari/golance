package server

import (
	"path/filepath"
	"testing"
)

// importersModule holds renames of exported package-level objects, whose
// importers are read from syntax unless syntax cannot speak for them.
var importersModule = map[string]string{
	"go.mod": "module example.com/imp\n\ngo 1.25\n",

	// The package is not named after its directory.
	"lib/lib.go": `package core

func «load»Load() int { return 1 }

type «tee»T struct{ V int }

func Extra() int { return 2 }

func «solo»Solo() {}

func «hidden»hidden() {}

var _ = hidden
`,
	// Only the test package can name its Extra.
	"lib/lib_test.go": `package core_test

import "testing"

func «testextra»Extra() {}

func TestExtra(t *testing.T) { Extra() }
`,

	"plain/plain.go": `package plain

import "example.com/imp/lib"

var _ = core.Load() + core.Extra()

var _ = core.Solo
`,
	"plain/plain_test.go": `package plain_test

import (
	"testing"

	"example.com/imp/lib"
)

func TestLoad(t *testing.T) { _ = core.Load() }
`,
	"alias/alias.go": "package alias\n\nimport l \"example.com/imp/lib\"\n\nvar _ = l.Load()\n",

	// A dot import shares the file block with the package.
	"dot/use.go": `package dot

import . "example.com/imp/lib"

func Use() int {
	Local := 1
	return Local + Load()
}
`,
	"dot/decl.go": "package dot\n\nfunc Declared() {}\n\nfunc Shown() {}\n",

	// The package name means something else in one function.
	"shadow/shadow.go": `package shadow

import "example.com/imp/lib"

type loader struct{ Load func() int }

func G(core loader) int { return core.Load() }

func H() int { return core.Load() }
`,

	"win/win.go":         "package win\n",
	"win/win_windows.go": "package win\n\nimport \"example.com/imp/lib\"\n\nvar _ = core.Load()\n",

	// Selects a name that does not exist yet.
	"never/doc.go":   "package never\n",
	"never/never.go": "//go:build never\n\npackage never\n\nimport \"example.com/imp/lib\"\n\nvar _ = core.Latent + core.Load()\n",

	// Embedding outside the declaring package names a field after T, which
	// a package that does not import it selects.
	"emb/emb.go": "package emb\n\nimport \"example.com/imp/lib\"\n\ntype Box struct{ *core.T }\n",
	"far/far.go": "package far\n\nimport \"example.com/imp/emb\"\n\nfunc F(b emb.Box) int { return b.T.V }\n",
}

func TestRename_ImportersReadFromSyntax(t *testing.T) {
	module, marks := renameMarks(importersModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label, newName string
		refused        string
		edits          int
	}{
		// plain, its test, alias, dot, shadow's H, win, never and the
		// declaration.
		{label: "load", newName: "Fetch", edits: 8},
		{label: "load", newName: "Local", refused: "Local"},
		{label: "load", newName: "Declared", refused: "Declared"},
		// Used only where the type checker is not asked.
		{label: "solo", newName: "solo", refused: "unexported"},
		{label: "load", newName: "Latent", refused: "cannot check"},
		{label: "hidden", newName: "Shown", refused: "Shown"},
		{label: "tee", newName: "U", edits: 3},
		{label: "testextra", newName: "Other", edits: 2},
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
			vetAll(t, applyRename(t, root, edit), "./...", []string{"linux", "windows"})
		})
	}
}
