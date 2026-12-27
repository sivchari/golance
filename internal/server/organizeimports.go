package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

// importChooser chooses among the packages of the import graph for file's
// missing imports, as gopls does: of those declaring every name the file
// uses, the one whose directory is nearest to it. It is nil until the
// workspace is loaded.
func (s *Server) importChooser(file string) langfeat.PackageChooser {
	ws := s.workspace()
	if ws == nil || ws.snap == nil {
		return nil
	}
	own, _ := s.pkgPathForFile(file)
	testFile := strings.HasSuffix(file, "_test.go")
	return func(name string, symbols []string) (string, string, bool) {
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
	}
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
