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
// standard library and the required modules.
const standardImportWait = 5 * time.Second

// importChooser answers for file's missing imports from the import graph, the
// standard library and the required modules. It chooses as gopls does: of the
// graph's packages declaring every name the file uses, the one whose
// directory is nearest to it, and only then a module's. It knows nothing
// until the workspace is loaded.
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
		StandardDeclares: func(name string, symbols []string) bool {
			return s.standardDeclares(ctx, ws, name, symbols)
		},
		Choose: func(name string, symbols []string) (string, string, bool) {
			if !testFile && strings.HasSuffix(name, "_test") {
				return "", "", false
			}
			best, nearest := "", -1
			for _, p := range packagesNamed(ws, name, nil) {
				pkg := ws.snap.Packages[p.path]
				if pkg == nil || len(pkg.GoFiles) == 0 || p.path == own || !importableFrom(own, p.path) {
					continue
				}
				if n := commonPrefixLen(file, pkg.GoFiles[0]); n > nearest && s.declaresAll(s.editorFiles(ws, pkg), name, symbols) {
					best, nearest = p.path, n
				}
			}
			if best == "" {
				best = s.requiredDeclaring(ctx, ws, own, name, symbols)
			}
			return best, name, best != ""
		},
	}
}

// requiredDeclaring returns the package called name of a required module
// outside the import graph that own can import and that exports each of
// symbols, the first by import path as gopls takes it, or "". It waits for
// the modules to be listed, so it is for a name nothing nearer declares.
func (s *Server) requiredDeclaring(ctx context.Context, ws *workspace, own, name string, symbols []string) string {
	deadline := s.stdDeadline(standardImportWait)
	trees, _ := listed(ctx, s.moduleTrees(ws), deadline)
	for _, p := range packagesNamed(ws, name, trees) {
		if !p.inGraph && importableFrom(own, p.path) {
			if declares, _ := s.sourceDeclares(ctx, p.tree, p.path, symbols, deadline); declares {
				return p.path
			}
		}
	}
	return ""
}

// standardDeclares reports whether a package of ws's standard library called
// name declares each of symbols. It reports true if that cannot be told,
// which leaves name to x/tools, as the standard library comes first.
func (s *Server) standardDeclares(ctx context.Context, ws *workspace, name string, symbols []string) bool {
	deadline := s.stdDeadline(standardImportWait)
	index, ok := s.stdIndexOf(ctx, ws, deadline)
	if !ok || len(index.dirs) == 0 {
		return true
	}
	return slices.ContainsFunc(index.byName[name], func(importPath string) bool {
		declares, known := s.sourceDeclares(ctx, index, importPath, symbols, deadline)
		return declares || !known
	})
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
