package langfeat

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/tools/go/ast/astutil"
)

// PackageChooser tells what is known of the packages a file may import. The
// zero PackageChooser knows nothing.
type PackageChooser struct {
	// Name returns the name of the package at importPath, or "" if unknown.
	Name func(importPath string) string
	// Declares reports whether the package at importPath declares each of
	// symbols.
	Declares func(importPath string, symbols []string) bool
	// Standard returns the packages of the standard library called name that
	// declare each of symbols. ok is false if that cannot be told.
	Standard func(name string, symbols []string) (importPaths []string, ok bool)
	// Choose returns the package to import for name, with which a file
	// qualifies symbols. ok is false if it knows none declaring all of them.
	Choose func(name string, symbols []string) (importPath, pkgName string, ok bool)
}

// OrganizeImportsChoosing is OrganizeImports with choose deciding, in the
// order goimports does, which package is imported for a missing name.
//
// x/tools scans the module cache for a name it cannot resolve, which takes
// seconds and can find a package of a module the build does not require, so
// what choose decides is imported before x/tools reads the file.
func OrganizeImportsChoosing(filename string, src []byte, local string, choose PackageChooser) ([]byte, error) {
	if choose.Choose != nil {
		src = importChosen(filename, src, choose)
	}
	return OrganizeImports(filename, src, local)
}

// importChosen returns src with the imports choose decides added. It returns
// src itself if there are none, or if src does not parse, which is for
// OrganizeImports to report.
func importChosen(filename string, src []byte, choose PackageChooser) []byte {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil || !addChosen(fset, file, filename, choose) {
		return src
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return src
	}
	return buf.Bytes()
}

// addChosen adds to file, read from filename, the imports choose decides. It
// reports whether it added any.
func addChosen(fset *token.FileSet, file *ast.File, filename string, choose PackageChooser) (changed bool) {
	needed := missingPackages(file, choose.Name)
	if len(needed) == 0 {
		return false
	}
	siblings := siblingFiles(filename, file.Name.Name, choose.Name)
	for _, name := range slices.Sorted(maps.Keys(needed)) {
		if siblings.declared[name] {
			continue
		}
		importPath, alias, ok := importToAdd(name, slices.Sorted(maps.Keys(needed[name])), siblings.imports[name], choose)
		if ok {
			changed = astutil.AddNamedImport(fset, file, alias, importPath) || changed
		}
	}
	return changed
}

// QualifierImportFix returns the CodeAction adding the import
// OrganizeImportsChoosing would add for name, which src, the content of
// filename, qualifies with. ok is false if it would add none, or would have
// to search the module cache for one. The title is the one gopls gives.
func QualifierImportFix(filename string, src []byte, local, name string, choose PackageChooser) (CodeAction, bool, error) {
	// What does not parse cannot be organized either.
	file, _, err := parseSource(filename, src)
	if err != nil || choose.Choose == nil {
		return CodeAction{}, false, err
	}
	selected := missingPackages(file, choose.Name)[name]
	if selected == nil {
		return CodeAction{}, false, nil
	}
	siblings := siblingFiles(filename, file.Name.Name, choose.Name)
	if siblings.declared[name] {
		return CodeAction{}, false, nil
	}
	importPath, alias, ok := importFor(filename, file.Name.Name, name, local, slices.Sorted(maps.Keys(selected)), siblings.imports[name], choose)
	if !ok {
		return CodeAction{}, false, nil
	}
	edit, err := importInsertEdit(filename, src, local, name, importPath)
	if err != nil {
		return CodeAction{}, false, err
	}
	return CodeAction{Title: fmt.Sprintf("Add import: %s %q", alias, importPath), Kind: ActionQuickFix, Edits: []Edit{edit}}, true, nil
}

// importFor is importToAdd including the choice it leaves to x/tools, among
// standard packages.
func importFor(filename, pkgName, name, local string, symbols []string, siblings []siblingImport, choose PackageChooser) (importPath, alias string, ok bool) {
	if _, taken := takenUnread(siblings, symbols); !taken {
		if standard, known := choose.Standard(name, symbols); !known || len(standard) > 1 {
			return standardImport(filename, pkgName, name, local, symbols)
		}
	}
	return importToAdd(name, symbols, siblings, choose)
}

// standardImport returns the import of the standard library x/tools adds to a
// file of package pkgName that selects symbols from name.
//
// local does not change which import that is. It is passed on because
// organizing under another one takes the lock on x/tools' shared setting
// exclusively.
func standardImport(filename, pkgName, name, local string, symbols []string) (importPath, alias string, ok bool) {
	// A file using nothing else, so that there is no other name x/tools
	// would search the module cache for.
	src := "package " + pkgName + "\n"
	for _, symbol := range symbols {
		src += "\nvar _ = " + name + "." + symbol + "\n"
	}
	out, err := OrganizeImports(filename, []byte(src), local)
	if err != nil {
		return "", "", false
	}
	file, err := parser.ParseFile(token.NewFileSet(), filename, out, parser.ImportsOnly)
	if err != nil || len(file.Imports) == 0 {
		return "", "", false
	}
	if spec := file.Imports[0]; spec.Name != nil {
		alias = spec.Name.Name
	}
	importPath, err = strconv.Unquote(file.Imports[0].Path.Value)
	return importPath, alias, err == nil
}

// takenUnread returns the sibling import x/tools takes without reading the
// package: one from which the siblings select all of symbols.
func takenUnread(siblings []siblingImport, symbols []string) (siblingImport, bool) {
	for _, sibling := range siblings {
		if !slices.ContainsFunc(symbols, func(symbol string) bool { return !sibling.selected[symbol] }) {
			return sibling, true
		}
	}
	return siblingImport{}, false
}

// missingPackages returns the names file selects from that it neither
// declares nor imports, with what it selects from each. nameOf is as for
// importedAs.
func missingPackages(file *ast.File, nameOf func(string) string) map[string]map[string]bool {
	needed := unresolvedQualifiers(file)
	for _, spec := range file.Imports {
		name, _ := importedAs(spec, nameOf)
		if name == "." {
			return nil // any name may be the dot import's
		}
		delete(needed, name)
	}
	maps.DeleteFunc(needed, func(name string, _ map[string]bool) bool { return types.Universe.Lookup(name) != nil })
	return needed
}

// importToAdd returns the import to add for name, from which a file selects
// symbols, given what the sibling files import under that name. ok is false
// if the choice is among standard packages, which x/tools makes, or if
// nothing here decides it.
//
// The order is that of x/tools: a sibling's import it can take unread, the
// standard library, another sibling's import, then the rest.
func importToAdd(name string, symbols []string, siblings []siblingImport, choose PackageChooser) (importPath, alias string, ok bool) {
	if sibling, ok := takenUnread(siblings, symbols); ok {
		return sibling.path, sibling.alias, true
	}
	switch standard, known := choose.Standard(name, symbols); {
	case !known || len(standard) > 1:
		return "", "", false
	case len(standard) == 1:
		return standard[0], "", true
	}
	for _, sibling := range siblings {
		if choose.Declares(sibling.path, symbols) {
			return sibling.path, sibling.alias, true
		}
	}
	importPath, pkgName, ok := choose.Choose(name, symbols)
	if !ok {
		return "", "", false
	}
	if pkgName != goimportsName(importPath) {
		alias = pkgName
	}
	return importPath, alias, true
}

// withoutUnusedImports returns src with the imports goimports would remove
// from it removed. ok is false if goimports would do more than that to its
// imports, or if src does not parse, which is for goimports to report.
func withoutUnusedImports(filename string, src []byte) (out []byte, ok bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, false
	}
	// goimports takes an import without a name to declare what its path
	// suggests, and looks no further if that accounts for every qualifier.
	assumed := func(string) string { return "" }
	used := unresolvedQualifiers(file)
	missing := maps.Clone(used)
	var unused []*ast.ImportSpec
	embedKept := false
	for _, spec := range file.Imports {
		name, importPath := importedAs(spec, assumed)
		delete(missing, name)
		if name != "_" && name != "." && importPath != "C" && used[name] == nil {
			unused = append(unused, spec)
		} else if importPath == "embed" {
			embedKept = true
		}
	}
	// goimports adds the import a go:embed directive needs.
	if !embedKept && bytes.Contains(src, []byte("//go:embed")) {
		return nil, false
	}
	if !allDeclared(filename, file.Name.Name, missing) {
		return nil, false
	}
	if len(unused) == 0 {
		return src, true
	}
	for _, spec := range unused {
		var alias string
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		_, importPath := importedAs(spec, assumed)
		astutil.DeleteNamedImport(fset, file, alias, importPath)
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// allDeclared reports whether each of names, which filename of package
// pkgName qualifies with, is declared by the universe or the package.
func allDeclared(filename, pkgName string, names map[string]map[string]bool) bool {
	var siblings map[string]bool
	for name := range names {
		if types.Universe.Lookup(name) != nil {
			continue
		}
		if siblings == nil {
			siblings = siblingFiles(filename, pkgName, func(string) string { return "" }).declared
		}
		if !siblings[name] {
			return false
		}
	}
	return true
}

// unresolvedQualifiers returns, by name, the exported names file selects from
// identifiers it does not declare, which is what goimports takes for uses of
// packages.
func unresolvedQualifiers(file *ast.File) map[string]map[string]bool {
	out := make(map[string]map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		// The parser's resolution is all there is for a file alone, as it
		// is for x/tools.
		if !ok || id.Obj != nil || !sel.Sel.IsExported() {
			return true
		}
		if out[id.Name] == nil {
			out[id.Name] = make(map[string]bool)
		}
		out[id.Name][sel.Sel.Name] = true
		return true
	})
	return out
}

// importedAs returns the name a file knows the import spec by, and its path.
// nameOf tells the name of a package imported without one.
func importedAs(spec *ast.ImportSpec, nameOf func(string) string) (name, importPath string) {
	importPath, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return "", ""
	}
	if spec.Name != nil {
		return spec.Name.Name, importPath
	}
	if name := nameOf(importPath); name != "" {
		return name, importPath
	}
	return goimportsName(importPath), importPath
}

// packageContext is what the other files of a file's package tell about the
// names it does not declare.
type packageContext struct {
	declared map[string]bool            // at package level
	imports  map[string][]siblingImport // by the name imported under
}

// siblingImport is a package the sibling files import.
type siblingImport struct {
	path, alias string
	selected    map[string]bool // what they select from it
}

// siblingFiles reads the other files of the package pkgName beside filename,
// naming their imports as importedAs does. Test files count only for a test
// file.
func siblingFiles(filename, pkgName string, nameOf func(string) string) packageContext {
	out := packageContext{declared: make(map[string]bool), imports: make(map[string][]siblingImport)}
	dir := filepath.Dir(filename)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	test := strings.HasSuffix(filename, "_test.go")
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || name == filepath.Base(filename) || !test && strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil || file.Name.Name != pkgName {
			continue
		}
		out.add(file, nameOf)
		for _, declared := range PackageLevelNames(file) {
			out.declared[declared] = true
		}
	}
	return out
}

// add records what file imports and selects from each import.
func (c *packageContext) add(file *ast.File, nameOf func(string) string) {
	selected := unresolvedQualifiers(file)
	for _, spec := range file.Imports {
		name, importPath := importedAs(spec, nameOf)
		if name == "" || name == "_" || name == "." || importPath == "C" {
			continue
		}
		i := slices.IndexFunc(c.imports[name], func(s siblingImport) bool { return s.path == importPath })
		if i < 0 {
			sibling := siblingImport{path: importPath, selected: make(map[string]bool)}
			if spec.Name != nil {
				sibling.alias = spec.Name.Name
			}
			i = len(c.imports[name])
			c.imports[name] = append(c.imports[name], sibling)
		}
		maps.Copy(c.imports[name][i].selected, selected[name])
	}
}

// PackageLevelNames returns the names file declares in its package's scope.
func PackageLevelNames(file *ast.File) []string {
	var out []string
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				out = append(out, d.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					out = append(out, s.Name.Name)
				case *ast.ValueSpec:
					for _, name := range s.Names {
						out = append(out, name.Name)
					}
				}
			}
		}
	}
	return out
}

// goimportsName is the name goimports takes an import of importPath to
// declare when it names none.
func goimportsName(importPath string) string {
	base := path.Base(importPath)
	if v, ok := strings.CutPrefix(base, "v"); ok {
		if _, err := strconv.Atoi(v); err == nil && path.Dir(importPath) != "." {
			base = path.Base(path.Dir(importPath))
		}
	}
	base = strings.TrimPrefix(base, "go-")
	if i := strings.IndexFunc(base, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }); i >= 0 {
		base = base[:i]
	}
	return base
}
