package server

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// exportNavModule is a package p whose in-package test file declares things
// for p's external test, a package util between the two, and that test.
var exportNavModule = map[string]string{
	goModName:          "module example.com/navet\n\ngo 1.26\n",
	"p/p.go":           "package p\n\n// T is shared.\ntype T struct{ n int }\n\n// New returns a T.\nfunc New() *T { return &T{} }\n\n// Box holds a V.\ntype Box[V any] struct{ v V }\n\ntype inner struct{ Field int }\n\nfunc (inner) Method() int { return 0 }\n",
	"p/export_test.go": "package p\n\n// Peek is only there under go test.\nfunc (t *T) Peek() int { return t.n }\n\n// Hidden is only there under go test.\nvar Hidden = New\n\n// Reset is only there under go test.\nfunc Reset(t *T) { t.n = 0 }\n\n// Named is only there under go test.\ntype Named interface{ Name() string }\n\n// Inner lets the external test name inner.\ntype Inner = inner\n\n// Value is only there under go test.\nfunc (b Box[V]) Value() V { return b.v }\n",
	"util/util.go":     "package util\n\nimport \"example.com/navet/p\"\n\n// Make returns p's type.\nfunc Make() *p.T { return p.New() }\n",
	"p/p_test.go":      "package p_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/navet/p\"\n\t\"example.com/navet/util\"\n)\n\ntype fake struct{}\n\nfunc (fake) Name() string { return \"\" }\n\nvar _ p.Named = fake{}\n\nfunc TestP(t *testing.T) {\n\t_ = p.Hidden().Peek()\n\t_ = util.Make().Peek()\n\tp.Reset(util.Make())\n\t_ = p.New()\n\t_ = p.Box[int]{}.Value()\n\tvar i p.Inner\n\t_ = i.Field + i.Method()\n}\n",
}

// TestRename_ExportTestNamesKeepTestsCompiling asserts that renaming a name
// declared in an in-package test file, or one such a file or the external
// test uses, leaves a module whose tests still compile, wherever the rename
// starts.
func TestRename_ExportTestNamesKeepTestsCompiling(t *testing.T) {
	s, paths := newIndexedServerOver(t, exportNavModule)
	root := filepath.Dir(paths[goModName])

	const (
		exportFile = "p/export_test.go"
		baseFile   = "p/p.go"
		testFile   = "p/p_test.go"
	)
	for _, tt := range []struct {
		file, name string
		occurrence int
		// declaredIn is the file declaring name, which a rename must change.
		declaredIn string
	}{
		{exportFile, "Hidden", 1, exportFile},
		{testFile, "Hidden", 1, exportFile},
		{exportFile, "Peek", 1, exportFile},
		{testFile, "Peek", 2, exportFile},
		{exportFile, "Reset", 1, exportFile},
		{testFile, "Reset", 1, exportFile},
		{exportFile, "Named", 1, exportFile},
		{testFile, "Named", 1, exportFile},
		{baseFile, "New", 1, baseFile},
		{testFile, "New", 1, baseFile},
		{"util/util.go", "New", 1, baseFile},
		{baseFile, "T", 1, baseFile},
		{exportFile, "T", 1, baseFile},
		{exportFile, "Value", 1, exportFile},
		{testFile, "Value", 1, exportFile},
		{baseFile, "Field", 1, baseFile},
		{testFile, "Field", 1, baseFile},
		{baseFile, "Method", 1, baseFile},
		{testFile, "Method", 1, baseFile},
		{exportFile, "Inner", 1, exportFile},
		{testFile, "Inner", 1, exportFile},
	} {
		t.Run(tt.file+"/"+tt.name, func(t *testing.T) {
			file := paths[tt.file]
			pos := identPositionIn(t, file, mustReadFile(t, file), tt.name, tt.occurrence)
			edits := golanceRenameEdits(t, s, root, file, pos, "Renamed")
			if !strings.Contains(edits[filepath.FromSlash(tt.declaredIn)], "Renamed") {
				t.Fatalf("rename left the declaration in %s; edited %v", tt.declaredIn, slices.Collect(maps.Keys(edits)))
			}

			renamed := t.TempDir()
			if err := os.CopyFS(renamed, os.DirFS(root)); err != nil {
				t.Fatalf("copy module: %v", err)
			}
			for rel, content := range edits {
				writeModuleFile(t, renamed, filepath.ToSlash(rel), content)
			}
			cmd := exec.Command("go", "vet", "./...")
			cmd.Dir = renamed
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("go vet after renaming (edited %d files): %v\n%s", len(edits), err, out)
			}
		})
	}
}
