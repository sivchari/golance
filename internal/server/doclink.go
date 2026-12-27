package server

import (
	"context"
	"fmt"
	"go/ast"
	"go/doc/comment"
	"go/token"
	"go/types"
	"iter"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/typecheck"
	"github.com/sivchari/golance/internal/xref"
)

// pkgGoDev is where a doc link points when the name it spells has no
// declaration to point at.
const pkgGoDev = "https://pkg.go.dev"

// docScope is what the doc links of one comment resolve against.
type docScope struct {
	pkg  *types.Package // declares the documented object; nil if predeclared
	file *ast.File      // declares it, nil if unknown
	fset *token.FileSet // of file
	base string         // of the links to what has no declaration to point at
	// workspace reports that pkg is one of the workspace's own, which has no
	// page to send a link to.
	workspace bool
	// load returns the package at an import path that pkg does not record,
	// its export data having no use for it; nil if it cannot.
	load func(path string) *types.Package
	// locate returns where obj is declared.
	locate func(obj types.Object) (token.Position, bool)
	// named holds where the links linkNames adds lead.
	named map[*comment.DocLink]token.Position
}

// markdown renders text, a doc comment's, as markdown. A doc link points at
// the declaration it names, where the name is spelled as the declaring file
// could spell it, and at its documentation page otherwise, as gopls points
// them.
func (d *docScope) markdown(text string) string {
	pr := comment.Printer{
		DocLinkURL: d.url,
		// The anchors the printer adds by default show as text in a hover.
		HeadingID: func(*comment.Heading) string { return "" },
	}
	return string(pr.Markdown(d.parse(text)))
}

// plaintext returns text as written, followed by where the declarations its
// doc links name are, which is how gopls shows a comment in plain text.
func (d *docScope) plaintext(text string) string {
	var b strings.Builder
	b.WriteString(text)
	seen := make(map[string]bool)
	for link := range docLinks(d.parse(text).Content) {
		label := plainText(link.Text)
		if seen[label] {
			continue
		}
		seen[label] = true
		if pos, ok := d.target(link); ok {
			if len(text) == b.Len() {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "[%s]: %s\n", label, positionURL(pos))
		}
	}
	return b.String()
}

func (d *docScope) parse(text string) *comment.Doc {
	p := comment.Parser{LookupPackage: d.lookupPackage, LookupSym: d.lookupSym}
	doc := p.Parse(text)
	d.linkNames(doc.Content)
	return doc
}

// docLinks yields the doc links of blocks, in order.
func docLinks(blocks []comment.Block) iter.Seq[*comment.DocLink] {
	return func(yield func(*comment.DocLink) bool) { walkDocLinks(blocks, yield) }
}

// walkDocLinks calls yield for each doc link of blocks until it returns
// false, which walkDocLinks reports.
func walkDocLinks(blocks []comment.Block, yield func(*comment.DocLink) bool) bool {
	for _, b := range blocks {
		var texts []comment.Text
		switch b := b.(type) {
		case *comment.Paragraph:
			texts = b.Text
		case *comment.Heading:
			texts = b.Text
		case *comment.List:
			for _, item := range b.Items {
				if !walkDocLinks(item.Content, yield) {
					return false
				}
			}
		}
		for _, t := range texts {
			if link, ok := t.(*comment.DocLink); ok && !yield(link) {
				return false
			}
		}
	}
	return true
}

func plainText(texts []comment.Text) string {
	var b strings.Builder
	for _, t := range texts {
		switch t := t.(type) {
		case comment.Plain:
			b.WriteString(string(t))
		case comment.Italic:
			b.WriteString(string(t))
		}
	}
	return b.String()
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
		if path, ok := importedNamed(d.pkg, name); ok {
			return path, true
		}
	}
	return comment.DefaultLookupPackage(name)
}

// importedNamed returns the path of the package called name among those pkg
// lists.
func importedNamed(pkg *types.Package, name string) (path string, ok bool) {
	// The documented object may be of a package only referred to, which a
	// decode writes into.
	typecheck.ReadScopes(func() {
		for _, imp := range pkg.Imports() {
			if imp.Name() == name {
				path, ok = imp.Path(), true
				return
			}
		}
	})
	return path, ok
}

// scopeLookup returns the object called name in pkg's package scope, nil if
// there is none. pkg may be one a decode is still writing into.
func scopeLookup(pkg *types.Package, name string) (obj types.Object) {
	typecheck.ReadScopes(func() { obj = pkg.Scope().Lookup(name) })
	return obj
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
		if obj := scopeLookup(pkg, name); obj != nil {
			return obj
		}
	}
	return types.Universe.Lookup(name)
}

func (d *docScope) url(link *comment.DocLink) string {
	if pos, ok := d.target(link); ok {
		return positionURL(pos)
	}
	return link.DefaultURL(d.base)
}

func positionURL(pos token.Position) string {
	return fmt.Sprintf("%s#%d,%d", linkURI(pos.Filename), pos.Line, pos.Column)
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
	if pos, ok := d.named[link]; ok {
		return pos, true
	}
	// A package spelled by its whole import path is not one the declaring
	// file names.
	if slices.ContainsFunc(link.Text, func(t comment.Text) bool {
		plain, ok := t.(comment.Plain)
		return ok && strings.Contains(string(plain), "/")
	}) {
		return token.Position{}, false
	}
	pkg := d.pkg
	if link.ImportPath != "" {
		if !d.names(link.ImportPath) {
			return token.Position{}, false
		}
		if link.Name == "" {
			return d.importSpec(link.ImportPath)
		}
		if pkg = d.linked(link.ImportPath); pkg == nil {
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
		// A name the imported package does not have leads to the import.
		if pkg != d.pkg {
			return d.importSpec(link.ImportPath)
		}
		return token.Position{}, false
	}
	return d.locate(obj)
}

// names reports whether a doc link spelling the package at path can point at
// its declarations: the declaring file names only what it imports, even its
// own package, unless that is a workspace one, which has no page instead.
func (d *docScope) names(path string) bool {
	switch {
	case d.pkg == nil:
		return false // a predeclared name's comment
	case d.pkg.Path() == path && d.workspace, d.file == nil:
		return true
	}
	return d.fileImport(path) != nil
}

// linked returns the package at path, which d.names.
func (d *docScope) linked(path string) *types.Package {
	if d.pkg.Path() == path {
		return d.pkg
	}
	return d.imported(path)
}

// imported returns the package at path, decoded in full, or nil.
func (d *docScope) imported(path string) *types.Package {
	if pkg := d.decoded(path); pkg != nil {
		return pkg
	}
	if d.load == nil {
		return nil
	}
	return d.load(path)
}

// decoded returns the package at path among those d.pkg lists, unless it has
// only been referred to so far and so lacks declarations.
func (d *docScope) decoded(path string) *types.Package {
	if d.pkg == nil {
		return nil
	}
	var found *types.Package
	typecheck.ReadScopes(func() {
		for _, imp := range d.pkg.Imports() {
			if imp.Path() == path && imp.Complete() {
				found = imp
			}
		}
	})
	return found
}

// fileImport returns the declaring file's import of path, if it has one.
func (d *docScope) fileImport(path string) *ast.ImportSpec {
	if d.file == nil {
		return nil
	}
	for _, spec := range d.file.Imports {
		if p, err := strconv.Unquote(spec.Path.Value); err == nil && p == path {
			return spec
		}
	}
	return nil
}

func (d *docScope) importSpec(path string) (token.Position, bool) {
	spec := d.fileImport(path)
	if spec == nil {
		return token.Position{}, false
	}
	return d.fset.Position(spec.Pos()), true
}

// docLinkName is what a name of a comment's doc link means.
type docLinkName struct {
	scope *docScope
	obj   types.Object    // nil for a package
	spec  *ast.ImportSpec // of the package, in the comment's file
	at    langfeat.Range  // of the name
}

// docLinkAt returns what the doc link name at cf means, ok=false if cf is on
// no name of a comment's link that means something, as gopls requires.
func (s *Server) docLinkAt(ctx context.Context, cf checkedFileResult) (docLinkName, bool) {
	link, ok := langfeat.DocLinkAt(cf.cp, cf.path, cf.offset)
	if !ok {
		return docLinkName{}, false
	}
	d := s.docResolver(ctx, cf.cp)
	d.pkg, d.fset, d.file = cf.cp.Package(), cf.cp.FileSet(), link.File
	obj, path, n := d.meaning(link.Names)
	if n != len(link.Names) {
		return docLinkName{}, false
	}
	name := docLinkName{scope: d, obj: obj, at: link.Range}
	if obj == nil {
		name.spec = d.fileImport(path)
	}
	return name, true
}

// predeclared reports whether n means what no source of the module declares.
func (n docLinkName) predeclared() bool {
	return n.obj != nil && (n.obj.Pkg() == nil || n.obj.Pkg() == types.Unsafe)
}

// declaration returns where what n means is declared.
func (n docLinkName) declaration() (xref.Location, bool) {
	if n.obj == nil {
		var named ast.Node = n.spec.Path
		if n.spec.Name != nil {
			named = n.spec.Name
		}
		return spanLocation(n.scope.fset.Position(named.Pos()), n.scope.fset.Position(named.End()))
	}
	start, ok := n.scope.locate(n.obj)
	if !ok {
		return xref.Location{}, false
	}
	end := start
	end.Column += len(n.obj.Name())
	return spanLocation(start, end)
}

// docResolver returns a docScope that finds declarations as seen from cp,
// still without what names resolve against.
func (s *Server) docResolver(ctx context.Context, cp *check.CheckedPackage) *docScope {
	return &docScope{
		locate: func(o types.Object) (token.Position, bool) { return s.declarationPosition(ctx, cp, o) },
		load: func(path string) *types.Package {
			ws := s.workspace()
			if ws == nil {
				return nil
			}
			dep, err := ws.depProvider.Package(ctx, path)
			if err != nil {
				return nil
			}
			return dep.Types()
		},
	}
}

// docScopeOf returns what text, the doc comment of what info describes as
// hovered in cp, resolves its links against. find supplies the source that
// declares it.
func (s *Server) docScopeOf(ctx context.Context, cp *check.CheckedPackage, info *langfeat.HoverInfo, find func(types.Object) (langfeat.Declaration, bool), style hoverStyle) *docScope {
	d := s.docResolver(ctx, cp)
	d.base = style.docLinkBase()
	// Only a doc link needs anything to resolve against.
	if !strings.Contains(info.Doc, "[") {
		return d
	}
	switch obj := info.Object.(type) {
	case nil:
		s.clauseScope(d, cp)
	case *types.PkgName:
		s.packageScope(ctx, d, obj.Imported())
	default:
		s.objectScope(ctx, d, cp, obj, find)
	}
	if d.pkg != nil {
		d.workspace = s.workspacePackage(d.pkg.Path())
	}
	return d
}

// clauseScope is the scope of the comment above the package clause of cp.
func (s *Server) clauseScope(d *docScope, cp *check.CheckedPackage) {
	d.pkg, d.fset = cp.Package(), cp.FileSet()
	for _, f := range cp.Files() {
		if f.Doc != nil {
			d.file = f
			return
		}
	}
}

// packageScope is the scope of pkg's own doc comment.
func (s *Server) packageScope(ctx context.Context, d *docScope, pkg *types.Package) {
	d.pkg = pkg
	if dep := s.dependency(ctx, pkg.Path()); dep != nil {
		d.pkg = dep.Types()
	}
	_, d.fset, d.file = s.packageDoc(pkg.Path())
}

// objectScope is the scope of obj's doc comment.
func (s *Server) objectScope(ctx context.Context, d *docScope, cp *check.CheckedPackage, obj types.Object, find func(types.Object) (langfeat.Declaration, bool)) {
	switch obj.Pkg() {
	case nil:
	case cp.Package():
		d.pkg, d.fset = cp.Package(), cp.FileSet()
		d.file = fileContaining(cp.Files(), obj.Pos())
	default:
		d.pkg = obj.Pkg()
		// The dependency's own source, whose documentation this is, also
		// names what the export data leaves out.
		if dep := s.dependency(ctx, d.pkg.Path()); dep != nil {
			d.pkg = dep.Types()
		}
		if decl, ok := find(obj); ok {
			d.fset, d.file = decl.Fset, decl.File
		}
	}
}

func (s *Server) workspacePackage(pkgPath string) bool {
	ws := s.workspace()
	if ws == nil {
		return false
	}
	pkg, ok := ws.snap.Packages[pkgPath]
	return ok && pkg.Root
}

// dependency returns the package at pkgPath checked from source, nil if it
// is a workspace package or cannot be checked.
func (s *Server) dependency(ctx context.Context, pkgPath string) *depcheck.CheckedPackage {
	ws := s.workspace()
	if ws == nil {
		return nil
	}
	if s.workspacePackage(pkgPath) {
		return nil
	}
	dep, err := ws.depProvider.Package(ctx, pkgPath)
	if err != nil {
		s.logger.Printf("server: doc links of %s: %v", pkgPath, err)
		return nil
	}
	return dep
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
	objPath, pathErr := typecheck.ObjectPath(depcheck.OriginObject(obj))
	// Without an index a package of the workspace is read from its source,
	// as a dependency is.
	if pkg, ok := ws.snap.Packages[pkgPath]; ok && pkg.Root {
		if resolver, ok := s.resolverFor(ctx, needOpened); ok {
			if pathErr != nil {
				return token.Position{}, false
			}
			loc, ok := resolver.TypeDeclaration(ctx, pkgPath, string(objPath))
			return token.Position{Filename: loc.File, Line: int(loc.Line), Column: int(loc.Col)}, ok
		}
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
