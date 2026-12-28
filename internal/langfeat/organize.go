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

// OrganizeImportsChoosing is OrganizeImports with choose deciding which
// package is imported for a missing name. A name that no package choose knows
// declares stays undeclared.
//
// OrganizeImports searches the module cache for such a name, which takes
// seconds and can find a package of a module the build does not require. It is
// what the zero PackageChooser, which knows no package, leaves it to.
func OrganizeImportsChoosing(filename string, src []byte, local string, choose PackageChooser) ([]byte, error) {
	if choose.Choose == nil {
		return OrganizeImports(filename, src, local)
	}
	// What does not parse is left for goimports to report.
	if fixed, _, ok := fixImports(filename, src, choose); ok {
		src = fixed
	}
	return organize(filename, src, local, formatOnly())
}

// fixImports returns src with its imports as goimports would leave them,
// adding what choose decides: an import nothing uses is removed, and one whose
// package's name its path does not tell is given that name. missing is true if
// a name src qualifies with is left without a declaration. ok is false if src
// does not parse.
func fixImports(filename string, src []byte, choose PackageChooser) (out []byte, missing, ok bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, false, false
	}
	needed, siblings, nameOf := unaccountedNames(filename, file, choose.Name)
	var added []siblingImport
	if choose.Choose != nil {
		for _, name := range slices.Sorted(maps.Keys(needed)) {
			importPath, alias, ok := importToAdd(name, slices.Sorted(maps.Keys(needed[name])), siblings.imports[name], choose)
			if ok {
				added = append(added, siblingImport{path: importPath, alias: alias})
			}
		}
	}
	missing = len(added) < len(needed)

	changed := removeUnused(fset, file, nameOf, missing)
	changed = nameImports(file, nameOf) || changed
	slices.SortFunc(added, func(a, b siblingImport) int { return strings.Compare(a.path, b.path) })
	for _, imp := range added {
		changed = astutil.AddNamedImport(fset, file, imp.alias, imp.path) || changed
	}
	// A go:embed directive needs the import even if nothing names it.
	if embeds(file) && !slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool { return spec.Path.Value == `"embed"` }) {
		changed = astutil.AddNamedImport(fset, file, "_", "embed") || changed
	}
	if !changed {
		return src, missing, true
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, false, false
	}
	return buf.Bytes(), missing, true
}

// unaccountedNames returns the names file qualifies with that nothing
// declares, with what it selects from each, what its sibling files tell, and
// how its imports are known. name, if not nil, tells a package's own name.
//
// As goimports does, it first takes an import without a name to declare what
// its path suggests, and asks for names only if that leaves one unaccounted
// for.
func unaccountedNames(filename string, file *ast.File, name func(string) string) (needed map[string]map[string]bool, siblings packageContext, nameOf func(string) string) {
	assumed := func(string) string { return "" }
	needed = missingPackages(file, assumed)
	if len(needed) == 0 {
		return needed, siblings, assumed
	}
	if nameOf = name; nameOf == nil {
		nameOf = assumed
	}
	siblings = siblingFiles(filename, file.Name.Name, nameOf)
	declared := func(name string, _ map[string]bool) bool { return siblings.declared[name] }
	maps.DeleteFunc(needed, declared)
	if len(needed) == 0 {
		return needed, siblings, assumed
	}
	needed = missingPackages(file, nameOf)
	maps.DeleteFunc(needed, declared)
	return needed, siblings, nameOf
}

// removeUnused removes the imports of file that it uses nothing of, as nameOf
// knows them. missing says that a name is left unaccounted for.
func removeUnused(fset *token.FileSet, file *ast.File, nameOf func(string) string, missing bool) (changed bool) {
	used := unresolvedQualifiers(file)
	var unused []*ast.ImportSpec
	for _, spec := range file.Imports {
		name, importPath := importedAs(spec, nameOf)
		switch {
		case name == "_" || name == "." || importPath == "C" || used[name] != nil:
		// The compiler requires the import for a go:embed directive.
		case importPath == "embed" && embeds(file):
			spec.Name, changed = &ast.Ident{Name: "_", NamePos: spec.Pos()}, true
		// A package whose name cannot be told may be the one a name left
		// over means.
		case missing && spec.Name == nil && nameOf(importPath) == "":
		default:
			unused = append(unused, spec)
		}
	}
	for _, spec := range unused {
		var alias string
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		_, importPath := importedAs(spec, nameOf)
		changed = astutil.DeleteNamedImport(fset, file, alias, importPath) || changed
	}
	return changed
}

// nameImports writes out the name of each import of file that it uses by a
// name the import's path does not tell.
func nameImports(file *ast.File, nameOf func(string) string) (changed bool) {
	used := unresolvedQualifiers(file)
	for _, spec := range file.Imports {
		name, importPath := importedAs(spec, nameOf)
		if spec.Name == nil && used[name] != nil && name != goimportsName(importPath) {
			spec.Name, changed = &ast.Ident{Name: name, NamePos: spec.Pos()}, true
		}
	}
	return changed
}

// embeds reports whether file has a go:embed directive.
func embeds(file *ast.File) bool {
	return slices.ContainsFunc(file.Comments, func(group *ast.CommentGroup) bool {
		return slices.ContainsFunc(group.List, func(c *ast.Comment) bool {
			rest, ok := strings.CutPrefix(c.Text, "//go:embed")
			return ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t')
		})
	})
}

// QualifierImportFix returns the CodeAction adding the import
// OrganizeImportsChoosing would add for name, which src, the content of
// filename, qualifies with. ok is false if it would add none. The title is the
// one gopls gives.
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
	importPath, alias, ok := importToAdd(name, slices.Sorted(maps.Keys(selected)), siblings.imports[name], choose)
	if !ok {
		return CodeAction{}, false, nil
	}
	edit, err := importInsertEdit(filename, src, local, name, importPath)
	if err != nil {
		return CodeAction{}, false, err
	}
	return CodeAction{Title: fmt.Sprintf("Add import: %s %q", alias, importPath), Kind: ActionQuickFix, Edits: []Edit{edit}}, true, nil
}

// missingPackages returns the names file selects from that it neither
// declares nor imports, with what it selects from each. nameOf is as for
// importedAs.
func missingPackages(file *ast.File, nameOf func(string) string) map[string]map[string]bool {
	needed := unresolvedQualifiers(file)
	for _, spec := range file.Imports {
		name, _ := importedAs(spec, nameOf)
		if name == "." {
			// What a dot import declares is exported, as a package's name
			// by convention is not.
			maps.DeleteFunc(needed, func(name string, _ map[string]bool) bool { return ast.IsExported(name) })
		}
		delete(needed, name)
	}
	maps.DeleteFunc(needed, func(name string, _ map[string]bool) bool { return types.Universe.Lookup(name) != nil })
	return needed
}

// importToAdd returns the import to add for name, from which a file selects
// symbols, given what the sibling files import under that name. ok is false
// if nothing known declares them all.
//
// The order is that of x/tools: a sibling's import it can take, the standard
// library, another sibling's import, then the rest.
func importToAdd(name string, symbols []string, siblings []siblingImport, choose PackageChooser) (importPath, alias string, ok bool) {
	standard, known := choose.Standard(name, symbols)
	for _, sibling := range siblings {
		// One from which the siblings select all of symbols is taken without
		// reading the package.
		if slices.Contains(standard, sibling.path) || !slices.ContainsFunc(symbols, func(symbol string) bool { return !sibling.selected[symbol] }) {
			return sibling.path, sibling.alias, true
		}
	}
	switch {
	case !known:
		return "", "", false
	case len(standard) > 0:
		return firstStandard(standard), "", true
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

// firstStandard returns the one of standard, the sorted paths of standard
// packages of one name, to import: the first by path, which puts crypto/rand
// before math/rand and html/template before text/template, except that
// math/rand/v2 precedes math/rand as in x/tools, which takes any other of a
// name at random.
func firstStandard(standard []string) string {
	if standard[0] == "math/rand" && slices.Contains(standard, "math/rand/v2") {
		return "math/rand/v2"
	}
	return standard[0]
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
