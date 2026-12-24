package server

import (
	"context"
	"fmt"
	"go/ast"
	"go/doc/comment"
	"go/token"
	"go/types"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/langfeat"
	"golang.org/x/tools/go/types/objectpath"
)

// pkgGoDev is where a doc link points when the name it spells has no
// declaration to point at.
const pkgGoDev = "https://pkg.go.dev"

// docScope is what the doc links of one comment resolve against.
type docScope struct {
	pkg  *types.Package // declares the documented object; nil if predeclared
	file *ast.File      // declares it, nil if unknown
	fset *token.FileSet // of file
	// locate returns where obj is declared.
	locate func(obj types.Object) (token.Position, bool)
}

// markdown renders text, a doc comment's, as markdown. A doc link points at
// the declaration it names, where the name is spelled as the declaring file
// could spell it, and at pkg.go.dev otherwise, as gopls points them.
func (d *docScope) markdown(text string) string {
	p := comment.Parser{LookupPackage: d.lookupPackage, LookupSym: d.lookupSym}
	pr := comment.Printer{
		DocLinkURL: d.url,
		// The anchors the printer adds by default show as text in a hover.
		HeadingID: func(*comment.Heading) string { return "" },
	}
	return string(pr.Markdown(p.Parse(text)))
}

func (d *docScope) lookupPackage(name string) (string, bool) {
	if d.pkg != nil {
		if d.file != nil {
			for _, spec := range d.file.Imports {
				if spec.Name != nil && spec.Name.Name == name {
					path, err := strconv.Unquote(spec.Path.Value)
					return path, err == nil
				}
			}
		}
		for _, imp := range d.pkg.Imports() {
			if imp.Name() == name {
				return imp.Path(), true
			}
		}
	}
	return comment.DefaultLookupPackage(name)
}

func (d *docScope) lookupSym(recv, name string) bool {
	if recv == "" {
		return lookupName(d.pkg, name) != nil
	}
	_, ok := lookupName(d.pkg, recv).(*types.TypeName)
	return ok
}

// lookupName returns what name means in pkg's package scope, or else
// everywhere.
func lookupName(pkg *types.Package, name string) types.Object {
	if pkg != nil {
		if obj := pkg.Scope().Lookup(name); obj != nil {
			return obj
		}
	}
	return types.Universe.Lookup(name)
}

func (d *docScope) url(link *comment.DocLink) string {
	if pos, ok := d.target(link); ok {
		return fmt.Sprintf("%s#%d,%d", linkURI(pos.Filename), pos.Line, pos.Column)
	}
	return link.DefaultURL(pkgGoDev)
}

// linkURI returns the file URI of path as gopls spells it in a link: the "@"
// of a module cache directory is left unescaped, unlike in [uri.File].
func linkURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path // a Windows drive letter
	}
	u := url.URL{Scheme: "file", Path: path}
	return u.String()
}

// target returns the declaration link names.
func (d *docScope) target(link *comment.DocLink) (token.Position, bool) {
	// A package spelled by its whole import path is not one the declaring
	// file names.
	if slices.ContainsFunc(link.Text, func(t comment.Text) bool {
		plain, ok := t.(comment.Plain)
		return ok && strings.Contains(string(plain), "/")
	}) {
		return token.Position{}, false
	}
	pkg := d.pkg
	if link.ImportPath != "" && (pkg == nil || pkg.Path() != link.ImportPath) {
		if link.Name == "" {
			return d.importSpec(link.ImportPath)
		}
		if pkg = d.imported(link.ImportPath); pkg == nil {
			return token.Position{}, false
		}
	}
	var obj types.Object
	if link.Recv == "" {
		obj = lookupName(pkg, link.Name)
	} else if typ, ok := lookupName(pkg, link.Recv).(*types.TypeName); ok {
		// A member the type does not have leads to the type.
		if obj, _, _ = types.LookupFieldOrMethod(typ.Type(), true, typ.Pkg(), link.Name); obj == nil {
			obj = typ
		}
	}
	if obj == nil {
		return token.Position{}, false
	}
	return d.locate(obj)
}

func (d *docScope) imported(path string) *types.Package {
	if d.pkg == nil {
		return nil
	}
	for _, imp := range d.pkg.Imports() {
		if imp.Path() == path {
			return imp
		}
	}
	return nil
}

func (d *docScope) importSpec(path string) (token.Position, bool) {
	if d.file == nil {
		return token.Position{}, false
	}
	for _, spec := range d.file.Imports {
		if p, err := strconv.Unquote(spec.Path.Value); err == nil && p == path {
			return d.fset.Position(spec.Pos()), true
		}
	}
	return token.Position{}, false
}

// docScopeOf returns what the doc comment of obj, hovered in cp, resolves
// its links against.
func (s *Server) docScopeOf(ctx context.Context, cp *check.CheckedPackage, obj types.Object) *docScope {
	d := &docScope{locate: func(o types.Object) (token.Position, bool) { return s.declarationPosition(ctx, cp, o) }}
	switch {
	case obj.Pkg() == nil:
	case obj.Pkg() == cp.Package():
		d.pkg, d.fset = cp.Package(), cp.FileSet()
		d.file = fileContaining(cp.Files(), obj.Pos())
	default:
		d.pkg = obj.Pkg()
		ws := s.workspace()
		if ws == nil {
			break
		}
		if pkg, ok := ws.snap.Packages[d.pkg.Path()]; ok && pkg.Root {
			break
		}
		// The dependency's own source, whose documentation this is, also
		// names what the export data leaves out.
		dep, err := ws.depProvider.Package(ctx, d.pkg.Path())
		if err != nil {
			s.logger.Printf("server: doc links of %s: %v", d.pkg.Path(), err)
			break
		}
		d.pkg, d.fset = dep.Types(), ws.depProvider.FileSet()
		if path, err := objectpath.For(depcheck.OriginObject(obj)); err == nil {
			if target, err := objectpath.Object(d.pkg, path); err == nil {
				d.file = fileContaining(dep.Files(), target.Pos())
			}
		}
	}
	return d
}

func fileContaining(files []*ast.File, pos token.Pos) *ast.File {
	for _, f := range files {
		if pos >= f.FileStart && pos <= f.FileEnd {
			return f
		}
	}
	return nil
}

// declarationPosition returns where obj, as seen from cp, is declared.
func (s *Server) declarationPosition(ctx context.Context, cp *check.CheckedPackage, obj types.Object) (token.Position, bool) {
	switch obj.Pkg() {
	case nil:
		return langfeat.BuiltinPosition(obj)
	case cp.Package():
		pos := cp.FileSet().Position(obj.Pos())
		ok := pos.IsValid()
		return pos, ok
	}
	ws := s.workspace()
	if ws == nil {
		return token.Position{}, false
	}
	pkgPath := obj.Pkg().Path()
	objPath, pathErr := objectpath.For(depcheck.OriginObject(obj))
	if pkg, ok := ws.snap.Packages[pkgPath]; ok && pkg.Root {
		resolver, ok := s.resolverOrWarn()
		if !ok || resolver == nil || pathErr != nil {
			return token.Position{}, false
		}
		loc, ok := resolver.TypeDeclaration(ctx, pkgPath, string(objPath))
		return token.Position{Filename: loc.File, Line: int(loc.Line), Column: int(loc.Col)}, ok
	}
	var (
		id   *ast.Ident
		fset *token.FileSet
		err  error
	)
	if pathErr == nil {
		id, fset, err = ws.depProvider.DeclAt(ctx, pkgPath, string(objPath))
	} else {
		id, fset, err = ws.depProvider.Decl(ctx, pkgPath, obj)
	}
	if err != nil {
		return token.Position{}, false
	}
	return fset.Position(id.Pos()), true
}
