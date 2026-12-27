package depindex

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"path/filepath"

	"github.com/sivchari/golance/internal/graph"
)

// builtinPath is the pseudo-package declaring the predeclared identifiers.
// Nothing imports it, so the graph never lists it.
const builtinPath = "builtin"

// builtinPackage returns the predeclared error interface, the only
// predeclared type with a method, located in the toolchain's builtin.go. It
// returns nil if that file cannot be read.
func builtinPackage(snap *graph.Snapshot, read func(string) ([]byte, error)) *rawPackage {
	path := filepath.Join(gorootSrc(snap), builtinPath, "builtin.go")
	src, err := read(path)
	if err != nil {
		return nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			if t := errorType(fset, spec); t != nil {
				return &rawPackage{path: builtinPath, types: map[string]*rawType{errorName: t}}
			}
		}
	}
	return nil
}

// gorootSrc returns the source directory of the standard library snap was
// resolved against, or of this binary's toolchain if snap includes none of
// it.
func gorootSrc(snap *graph.Snapshot) string {
	// Every program links "runtime"; most import "errors".
	for _, path := range []string{"runtime", "errors"} {
		if std, ok := snap.Packages[path]; ok {
			return filepath.Dir(std.Dir)
		}
	}
	return filepath.Join(build.Default.GOROOT, "src")
}

// errorType returns spec as the declaration of the error interface, or nil
// if it declares something else.
func errorType(fset *token.FileSet, spec ast.Spec) *rawType {
	ts, ok := spec.(*ast.TypeSpec)
	if !ok || ts.Name.Name != errorName {
		return nil
	}
	iface, ok := ts.Type.(*ast.InterfaceType)
	if !ok || len(iface.Methods.List) != 1 || len(iface.Methods.List[0].Names) != 1 {
		return nil
	}
	method := rawMethod{name: "Error", sig: "()(string)", pos: positionOf(fset, iface.Methods.List[0].Names[0])}
	return &rawType{pos: positionOf(fset, ts.Name), iface: true, methods: []rawMethod{method}}
}
