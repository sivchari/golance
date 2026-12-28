package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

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
			// What was just written may import what the graph lacks yet.
			trees, _ := s.completionTrees(ctx, ws)
			return listedName(trees, importPath)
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
	trees, _ := listed(ctx, s.moduleTrees(ws))
	for _, p := range packagesNamed(ws, name, trees) {
		if !p.inGraph && importableFrom(own, p.path) {
			if declares, _ := s.sourceDeclares(ctx, p.tree, p.path, symbols); declares {
				return p.path
			}
		}
	}
	return ""
}

// standardPackages returns the packages of ws's standard library called name
// that declare each of symbols. ok is false if that cannot be told: the
// library is not found, or ctx ends before it is read.
func (s *Server) standardPackages(ctx context.Context, ws *workspace, name string, symbols []string) (importPaths []string, ok bool) {
	index, ok := s.stdIndexOf(ctx, ws)
	if !ok || len(index.dirs) == 0 {
		return nil, false
	}
	for _, importPath := range index.byName[name] {
		declares, known := s.sourceDeclares(ctx, index, importPath, symbols)
		if !known {
			return nil, false
		}
		if declares {
			importPaths = append(importPaths, importPath)
		}
	}
	return importPaths, true
}

// listedName returns the name of the package at importPath as trees list it,
// or "" if none does.
func listedName(trees []*sourceTree, importPath string) string {
	for _, tree := range trees {
		if _, ok := tree.dirs[importPath]; !ok {
			continue
		}
		for name, paths := range tree.byName {
			if slices.Contains(paths, importPath) {
				return name
			}
		}
	}
	return ""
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
