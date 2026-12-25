package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/stdversion"
	"github.com/sivchari/golance/internal/typecheck"
	"golang.org/x/tools/go/ast/astutil"
)

// declarationFinder returns a lookup of the source declaring objects of
// other packages, for one request: it parses each file once.
func (s *Server) declarationFinder(ctx context.Context) func(types.Object) (langfeat.Declaration, bool) {
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	return func(obj types.Object) (langfeat.Declaration, bool) {
		ws := s.workspace()
		if ws == nil || obj.Pkg() == nil {
			return langfeat.Declaration{}, false
		}
		pkgPath := obj.Pkg().Path()
		objPath, pathErr := typecheck.ObjectPath(depcheck.OriginObject(obj))
		if pathErr == nil {
			if decl, ok := s.indexedDeclaration(ctx, obj, string(objPath), fset, files); ok {
				return decl, true
			}
		}
		var (
			id    *ast.Ident
			depFS *token.FileSet
			err   error
		)
		if pathErr == nil {
			id, depFS, err = ws.depProvider.DeclAt(ctx, pkgPath, string(objPath))
		} else {
			id, depFS, err = ws.depProvider.Decl(ctx, pkgPath, obj)
		}
		if err != nil {
			return langfeat.Declaration{}, false
		}
		dep, err := ws.depProvider.Package(ctx, pkgPath)
		if err != nil {
			return langfeat.Declaration{}, false
		}
		file := fileContaining(dep.Files(), id.Pos())
		if file == nil {
			return langfeat.Declaration{}, false
		}
		return langfeat.Declaration{Fset: depFS, File: file, Pos: id.Pos()}, true
	}
}

// indexedDeclaration returns where the facts index says obj, at objPath of
// its package, is declared: parsing that one file costs far less than
// type-checking the package. fset and files hold what was parsed before.
func (s *Server) indexedDeclaration(ctx context.Context, obj types.Object, objPath string, fset *token.FileSet, files map[string]*ast.File) (langfeat.Declaration, bool) {
	resolver, ok := s.resolverOrWarn(ctx)
	if !ok || resolver == nil {
		return langfeat.Declaration{}, false
	}
	loc, ok := resolver.TypeDeclaration(ctx, obj.Pkg().Path(), objPath)
	if !ok {
		return langfeat.Declaration{}, false
	}
	file, seen := files[loc.File]
	if !seen {
		file = s.parseSource(fset, loc.File, parser.ParseComments)
		files[loc.File] = file
	}
	pos, ok := identPosAt(fset, file, int(loc.Line), int(loc.Col), obj.Name())
	return langfeat.Declaration{Fset: fset, File: file, Pos: pos}, ok
}

// parseSource parses path as it is currently open, nil if it cannot be read
// or parsed.
func (s *Server) parseSource(fset *token.FileSet, path string, mode parser.Mode) *ast.File {
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil
	}
	file, err := parser.ParseFile(fset, path, text, mode|parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	return file
}

// identPosAt returns the position of the identifier name at line and col of
// file, ok false if the file no longer has it there.
func identPosAt(fset *token.FileSet, file *ast.File, line, col int, name string) (token.Pos, bool) {
	if file == nil {
		return token.NoPos, false
	}
	tf := fset.File(file.FileStart)
	if tf == nil || line < 1 || line > tf.LineCount() {
		return token.NoPos, false
	}
	pos := tf.LineStart(line) + token.Pos(col-1)
	if pos > file.FileEnd {
		return token.NoPos, false
	}
	path, _ := astutil.PathEnclosingInterval(file, pos, pos)
	if len(path) == 0 {
		return token.NoPos, false
	}
	id, ok := path[0].(*ast.Ident)
	return pos, ok && id.Pos() == pos && id.Name == name
}

// packageDoc returns the doc comment of the package at pkgPath and the file
// that has it.
func (s *Server) packageDoc(pkgPath string) (text string, fset *token.FileSet, file *ast.File) {
	ws := s.workspace()
	if ws == nil {
		return "", nil, nil
	}
	pkg, ok := ws.snap.Packages[pkgPath]
	if !ok {
		return "", nil, nil
	}
	fset = token.NewFileSet()
	for _, name := range pkg.GoFiles {
		if !filepath.IsAbs(name) {
			name = filepath.Join(pkg.Dir, name)
		}
		// The imports name the packages the comment's links are spelled by.
		f := s.parseSource(fset, name, parser.ParseComments|parser.ImportsOnly)
		if f != nil && f.Doc != nil {
			return f.Doc.Text(), fset, f
		}
	}
	return "", nil, nil
}

// moduleLines describes the package of cp under a hover on its name, "" if
// no go.mod is above it.
func (s *Server) moduleLines(cp *check.CheckedPackage) string {
	dir := cp.Dir()
	for {
		data, err := s.overlay.ReadFile(filepath.Join(dir, "go.mod"))
		if err != nil {
			parent := filepath.Dir(dir)
			if parent == dir {
				return ""
			}
			dir = parent
			continue
		}
		mod, goVersion := moduleDirectives(string(data))
		if mod == "" {
			return ""
		}
		lines := " - Package path: " + cp.PkgPath() + "\n - Module: " + mod
		if goVersion != "" {
			lines += "\n - Language version: " + languageVersion(goVersion)
		}
		return lines
	}
}

const moduleDirective = "module"

// moduleDirectives returns the module path and the Go version a go.mod
// states, "" for what it does not.
func moduleDirectives(gomod string) (modulePath, goVersion string) {
	for line := range strings.Lines(gomod) {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case moduleDirective:
			modulePath = fields[1]
			if unquoted, err := strconv.Unquote(modulePath); err == nil {
				modulePath = unquoted
			}
		case "go":
			goVersion = fields[1]
		}
	}
	return modulePath, goVersion
}

// privatePath reports whether a prefix of pkgPath matches one of the
// comma-separated glob patterns, as the go command matches GOPRIVATE.
func privatePath(patterns, pkgPath string) bool {
	elements := strings.Split(pkgPath, "/")
	for pattern := range strings.SplitSeq(patterns, ",") {
		pattern = strings.TrimSuffix(pattern, "/")
		n := strings.Count(pattern, "/") + 1
		if pattern == "" || n > len(elements) {
			continue
		}
		if ok, err := path.Match(pattern, strings.Join(elements[:n], "/")); err == nil && ok {
			return true
		}
	}
	return false
}

var languageRE = regexp.MustCompile(`^\d+\.\d+`)

func languageVersion(goVersion string) string {
	return "go" + languageRE.FindString(goVersion)
}

// sinceLine says which Go release added what link names, "" if it has been
// there from the start or is not in the standard library.
func sinceLine(link langfeat.Link) string {
	if link.Fragment == "" || link.PkgPath == "unsafe" {
		return ""
	}
	minor := stdversion.Since(link.PkgPath, link.Fragment)
	if minor == 0 {
		return ""
	}
	return "Added in go1." + strconv.Itoa(minor)
}

// versionDirRE matches the directory of a module in the module cache, up to
// the version that ends its name.
var versionDirRE = regexp.MustCompile(`@(v\d[^/]*)`)

// linkURL returns the URL of link's documentation page, "" if it has none.
// The page of a dependency is that of the version in use.
func (s *Server) linkURL(link langfeat.Link, style hoverStyle) string {
	if link.PkgPath == "" || style.linkTarget == "" || !style.links {
		return ""
	}
	if privatePath(os.Getenv("GOPRIVATE"), link.PkgPath) {
		return ""
	}
	pagePath := link.PkgPath
	if ws := s.workspace(); ws != nil {
		if pkg, ok := ws.snap.Packages[link.PkgPath]; ok && !pkg.Root {
			pagePath = versionedPath(pagePath, filepath.ToSlash(pkg.Dir))
		}
	}
	url := "https://" + style.linkTarget + "/" + pagePath
	if link.Fragment != "" {
		url += "#" + link.Fragment
	}
	return url
}

// versionedPath spells the import path of the package in dir with the version
// of its module, if dir is in the module cache.
func versionedPath(importPath, dir string) string {
	m := versionDirRE.FindStringSubmatchIndex(dir)
	if m == nil {
		return importPath
	}
	sub := dir[m[1]:] // the package's directory within its module
	mod, ok := strings.CutSuffix(importPath, sub)
	if !ok {
		return importPath
	}
	return mod + "@" + dir[m[2]:m[3]] + sub
}
