package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

// standardImportWait bounds how long organizing imports waits to read the
// standard library.
const standardImportWait = 5 * time.Second

// importChooser answers for file's missing imports from the import graph and
// the standard library. It chooses as gopls does: of the graph's packages
// declaring every name the file uses, the one whose directory is nearest to
// it. It knows nothing until the workspace is loaded.
func (s *Server) importChooser(ctx context.Context, file string) langfeat.PackageChooser {
	ws := s.workspace()
	if ws == nil || ws.snap == nil {
		return langfeat.PackageChooser{}
	}
	own, _ := s.pkgPathForFile(file)
	testFile := strings.HasSuffix(file, "_test.go")
	return langfeat.PackageChooser{
		Name: func(importPath string) string {
			if pkg := ws.snap.Packages[importPath]; pkg != nil {
				return pkg.Name
			}
			return ""
		},
		Declares: func(importPath string, symbols []string) bool {
			pkg := ws.snap.Packages[importPath]
			return pkg != nil && s.declaresAll(s.editorFiles(ws, pkg), pkg.Name, symbols)
		},
		Standard: func(name string, symbols []string) ([]string, bool) {
			return s.standardPackages(ctx, ws, name, symbols)
		},
		Choose: func(name string, symbols []string) (string, string, bool) {
			if !testFile && strings.HasSuffix(name, "_test") {
				return "", "", false
			}
			best, nearest := "", -1
			for _, path := range ws.pkgNameIndex[name] {
				pkg := ws.snap.Packages[path]
				if pkg == nil || len(pkg.GoFiles) == 0 || path == own || !importableFrom(own, path) {
					continue
				}
				if n := commonPrefixLen(file, pkg.GoFiles[0]); n > nearest && s.declaresAll(s.editorFiles(ws, pkg), name, symbols) {
					best, nearest = path, n
				}
			}
			return best, name, best != ""
		},
	}
}

// standardPackages returns the packages of ws's standard library called name
// that declare each of symbols. ok is false if they are not all read in time.
func (s *Server) standardPackages(ctx context.Context, ws *workspace, name string, symbols []string) (importPaths []string, ok bool) {
	deadline := s.stdDeadline(standardImportWait)
	index, ok := s.stdIndexOf(ctx, ws, deadline)
	if !ok || index.src == "" {
		return nil, false
	}
	for _, importPath := range index.byName[name] {
		pkg, ok := s.stdPackageOf(ctx, index, importPath, deadline)
		if !ok {
			return nil, false
		}
		if !slices.ContainsFunc(symbols, func(symbol string) bool {
			return !slices.ContainsFunc(pkg.symbols, func(declared langfeat.UnimportedSymbol) bool { return declared.Name == symbol })
		}) {
			importPaths = append(importPaths, importPath)
		}
	}
	return importPaths, true
}

// editorFiles returns the Go files of pkg as the editor has them, which adds
// those open and not yet saved.
func (s *Server) editorFiles(ws *workspace, pkg *graph.Package) []string {
	files := slices.Clone(pkg.GoFiles)
	for _, path := range s.overlay.OpenFilesInDir(pkg.Dir) {
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") && !slices.Contains(files, path) &&
			!ws.graphSrc.FileExcluded(path, s.overlay.ReadFile, true) {
			files = append(files, path)
		}
	}
	return files
}

func commonPrefixLen(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// declaresAll reports whether the files of package pkgName declare each of the
// exported names at package level.
func (s *Server) declaresAll(files []string, pkgName string, names []string) bool {
	missing := slices.Clone(names)
	for _, file := range files {
		if len(missing) == 0 {
			break
		}
		src, err := s.overlay.ReadFile(file)
		if err != nil {
			continue
		}
		// A file being typed into has syntax errors, and what parses counts.
		parsed, _ := parser.ParseFile(token.NewFileSet(), file, src, parser.SkipObjectResolution)
		if parsed.Name == nil || parsed.Name.Name != pkgName {
			continue
		}
		declared := langfeat.PackageLevelNames(parsed)
		missing = slices.DeleteFunc(missing, func(name string) bool {
			return ast.IsExported(name) && slices.Contains(declared, name)
		})
	}
	return len(missing) == 0
}
