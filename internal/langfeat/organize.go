package langfeat

import (
	"bytes"
	"go/ast"
	"go/build"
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

// PackageChooser returns the package to import for name, with which a file
// qualifies symbols. ok is false if it knows none declaring all of them.
type PackageChooser func(name string, symbols []string) (importPath, pkgName string, ok bool)

// OrganizeImportsChoosing is OrganizeImports with choose deciding which
// package is imported for a name that neither a sibling file's imports nor
// the standard library resolves.
//
// x/tools alone scans the module cache for such a name, which can find a
// package of a module the build does not even require.
func OrganizeImportsChoosing(filename string, src []byte, choose PackageChooser) ([]byte, error) {
	out, err := OrganizeImports(filename, src)
	if err != nil || choose == nil {
		return out, err
	}
	fixed, changed, err := importChosen(filename, src, out, choose)
	if err != nil || !changed {
		return out, err
	}
	return OrganizeImports(filename, fixed)
}

// importChosen returns src with an import added for each name choose answers
// differently than organized, src's organized form, does.
func importChosen(filename string, src, organized []byte, choose PackageChooser) (fixed []byte, changed bool, err error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, false, err
	}
	done, err := parser.ParseFile(token.NewFileSet(), filename, organized, parser.ImportsOnly)
	if err != nil {
		return nil, false, err
	}
	if !addChosen(fset, file, filename, done, choose) {
		return nil, false, nil
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

// addChosen adds to file, read from filename, the imports choose answers
// differently than done, its organized form. It reports whether it added any.
func addChosen(fset *token.FileSet, file *ast.File, filename string, done *ast.File, choose PackageChooser) (changed bool) {
	needed := unresolvedQualifiers(file)
	imported := importsByName(file)
	if imported["."] != "" {
		return false // any name may be the dot import's
	}
	siblings := siblingFiles(filename, file.Name.Name)
	added := importsByName(done)
	for _, name := range slices.Sorted(maps.Keys(needed)) {
		if imported[name] != "" || siblings.declared[name] || types.Universe.Lookup(name) != nil {
			continue
		}
		current := added[name]
		if current != "" && (siblings.imported[current] || inGoroot(current)) {
			continue
		}
		importPath, pkgName, ok := choose(name, slices.Sorted(maps.Keys(needed[name])))
		if !ok || importPath == current {
			continue
		}
		alias := ""
		if pkgName != goimportsName(importPath) {
			alias = pkgName
		}
		changed = astutil.AddNamedImport(fset, file, alias, importPath) || changed
	}
	return changed
}

// unresolvedQualifiers returns, by name, what file selects from identifiers
// it does not declare.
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
		if !ok || id.Obj != nil {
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

// importsByName returns the path file imports under each name.
func importsByName(file *ast.File) map[string]string {
	out := make(map[string]string, len(file.Imports))
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := goimportsName(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		out[name] = importPath
	}
	return out
}

// packageContext is what the other files of a file's package tell about the
// names it does not declare.
type packageContext struct {
	declared map[string]bool // at package level
	imported map[string]bool // by path
}

// siblingFiles reads the other files of the package pkgName beside filename.
// Test files count only for a test file.
func siblingFiles(filename, pkgName string) packageContext {
	out := packageContext{declared: make(map[string]bool), imported: make(map[string]bool)}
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
		for _, importPath := range importsByName(file) {
			out.imported[importPath] = true
		}
		for _, declared := range PackageLevelNames(file) {
			out.declared[declared] = true
		}
	}
	return out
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

// inGoroot reports whether importPath is of the standard library.
func inGoroot(importPath string) bool {
	first, _, _ := strings.Cut(importPath, "/")
	if strings.Contains(first, ".") {
		return false
	}
	// A binary built with -trimpath may know no GOROOT to look into.
	if build.Default.GOROOT == "" {
		return true
	}
	info, err := os.Stat(filepath.Join(build.Default.GOROOT, "src", filepath.FromSlash(importPath)))
	return err == nil && info.IsDir()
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
