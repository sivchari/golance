package depexport

import (
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// TestCache_ExportData_CgoStandardPackagesAreCompleteForLinux pins the
// standard library's cgo packages as complete, persisted and free of invalid
// types in their exported API. It loads the graph for linux, where net has
// cgo files, so that every host checks the same thing.
func TestCache_ExportData_CgoStandardPackagesAreCompleteForLinux(t *testing.T) {
	t.Setenv("GOOS", "linux")
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod": "module example.com/cgostd\n\ngo 1.26\n",
		"a.go":   "package cgostd\n\nimport (\n\t\"net/http\"\n\t\"os/user\"\n)\n\n// H is a fixture value.\nvar H http.Handler\n\n// U is a fixture value.\nvar U *user.User\n",
	})
	meta := loadDir(t, root)
	_, netFiles, _, ok := meta.Package("net")
	if !ok || !slices.ContainsFunc(netFiles, func(f string) bool { return filepath.Base(f) == "cgo_unix_cgo.go" }) {
		t.Fatalf("net's files do not include cgo_unix_cgo.go; the fixture no longer exercises cgo: %v", netFiles)
	}
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	c := freshCache(cas, meta)

	for _, path := range []string{"net", "os/user", "net/http"} {
		data, complete, ok, err := c.ExportDataComplete(path)
		if err != nil || !ok {
			t.Fatalf("ExportDataComplete(%s): ok=%v err=%v", path, ok, err)
		}
		if !complete {
			t.Errorf("ExportDataComplete(%s): complete = false, want true", path)
			continue
		}
		mustHit(t, freshCache(cas, meta), path)
		pkg, err := typecheck.ReadExport(data, token.NewFileSet(), path, typecheck.NewCache())
		if err != nil {
			t.Fatalf("ReadExport(%s): %v", path, err)
		}
		for _, decl := range invalidExports(pkg) {
			t.Errorf("%s exports an invalid type: %s", path, decl)
		}
	}
}

// TestCache_ExportData_CgoInvalidTypesRoundTrip pins that export data whose
// API has invalid types, which is what C's types become, is persisted, reads
// back with those declarations, and keeps one identity for the dependency
// across its importers.
func TestCache_ExportData_CgoInvalidTypesRoundTrip(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	// use and lib are their own modules, so both are dependencies of app.
	writeTree(t, root, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.26\n\nrequire (\n\texample.com/lib v0.0.0\n\texample.com/use v0.0.0\n)\n\nreplace (\n\texample.com/lib => ./lib\n\texample.com/use => ./use\n)\n",
		"app.go":     "package app\n\nimport \"example.com/use\"\n\n// A is a fixture value.\nvar A = use.H\n",
		"lib/go.mod": "module example.com/lib\n\ngo 1.26\n",
		"lib/lib.go": "package lib\n\n// #include <stddef.h>\nimport \"C\"\n\n// Handle is a fixture type.\ntype Handle C.int\n\n// Raw is a fixture alias.\ntype Raw = C.int\n\n// Box is a fixture type.\ntype Box struct {\n\tP *C.char\n\tN int\n}\n\n// Get is a fixture function.\nfunc Get() (Handle, *Box) { return 0, nil }\n",
		"use/go.mod": "module example.com/use\n\ngo 1.26\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\n",
		"use/use.go": "package use\n\nimport \"example.com/lib\"\n\n// H and B are fixture values.\nvar H, B = lib.Get()\n",
	})
	meta := loadDir(t, root)
	cas, err := store.OpenCAS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCAS: %v", err)
	}
	mustExport(t, freshCache(cas, meta), "example.com/use")

	later := freshCache(cas, meta)
	fset, decoded := token.NewFileSet(), typecheck.NewCache()
	read := func(path string) *types.Package {
		pkg, err := typecheck.ReadExport(mustHit(t, later, path), fset, path, decoded)
		if err != nil {
			t.Fatalf("ReadExport(%s): %v", path, err)
		}
		return pkg
	}
	use := read("example.com/use")
	lib := read("example.com/lib")

	box := lib.Scope().Lookup("Box")
	if box == nil || lib.Scope().Lookup("Raw") == nil {
		t.Fatalf("lib lost its cgo declarations: %v", lib.Scope().Names())
	}
	b, ok := use.Scope().Lookup("B").Type().(*types.Pointer)
	if !ok || b.Elem() != box.Type() {
		t.Errorf("use.B = %v, want a pointer to the very lib.Box", use.Scope().Lookup("B").Type())
	}
	if h := use.Scope().Lookup("H").Type(); h != lib.Scope().Lookup("Handle").Type() {
		t.Errorf("use.H = %v, want the very lib.Handle", h)
	}
}

// invalidExports returns the exported declarations, fields and methods of
// pkg whose type mentions an invalid type.
func invalidExports(pkg *types.Package) []string {
	var bad []string
	check := func(obj types.Object, typ types.Type) {
		if obj.Exported() && strings.Contains(types.TypeString(typ, nil), "invalid type") {
			bad = append(bad, obj.String())
		}
	}
	for _, name := range pkg.Scope().Names() {
		obj := pkg.Scope().Lookup(name)
		if !obj.Exported() {
			continue
		}
		tn, isType := obj.(*types.TypeName)
		if !isType {
			check(obj, obj.Type())
			continue
		}
		named, isNamed := tn.Type().(*types.Named)
		if !isNamed {
			check(obj, types.Unalias(tn.Type()))
			continue
		}
		for m := range named.Methods() {
			check(m, m.Type())
		}
		st, isStruct := named.Underlying().(*types.Struct)
		if !isStruct {
			check(obj, named.Underlying())
			continue
		}
		for f := range st.Fields() {
			check(f, f.Type())
		}
	}
	return bad
}
