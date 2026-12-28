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

// importChooser answers for the missing imports of file, whose text is src,
// from the import graph, the standard library and the required modules. Of the packages declaring every
// name the file uses, it chooses the one completion would offer first. It
// knows nothing until the workspace is loaded.
func (s *Server) importChooser(ctx context.Context, file string, src []byte) langfeat.PackageChooser {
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
			// The siblings' imports of the name were looked at before this.
			lookup := rankingLookup(ws, own, nil)
			// As completion offers none of them: one the file imports, under
			// whatever name, does not go by this one.
			lookup.imported = importsOf(file, src)
			best := s.firstDeclaring(ctx, ws, lookup.named(name), symbols)
			if best == "" {
				// Listing the modules takes a while after opening, so only a
				// name the graph has nothing for waits for it.
				lookup.trees, _ = s.completionTrees(ctx, ws)
				best = s.firstDeclaring(ctx, ws, lookup.named(name), symbols)
			}
			return best, name, best != ""
		},
	}
}

// firstDeclaring returns the first of choices that exports each of symbols,
// or "".
func (s *Server) firstDeclaring(ctx context.Context, ws *workspace, choices []packageChoice, symbols []string) string {
	for _, c := range choices {
		if !c.inGraph {
			if declares, _ := s.sourceDeclares(ctx, c.tree, c.path, symbols); declares {
				return c.path
			}
		} else if pkg := ws.snap.Packages[c.path]; len(pkg.GoFiles) > 0 && s.declaresAll(s.editorFiles(ws, pkg), c.name, symbols) {
			return c.path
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
