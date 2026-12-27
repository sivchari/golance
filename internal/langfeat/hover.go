package langfeat

import (
	"go/ast"
	"go/build"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
	"golang.org/x/tools/go/ast/astutil"
)

// HoverInfo is the result of a Hover query: the parts a hover is written
// from, and the source range of what the query resolved.
type HoverInfo struct {
	// Signature is the declaration shown for the object.
	Signature string
	// Note follows the signature's first line as a comment: the layout of a
	// declared type or field, or the embedded fields a selection goes through.
	Note string
	// Brief is the signature on one line, where Signature is longer.
	Brief string
	// Doc is the doc comment. For an object of another package it needs that
	// package's source: see Declared.
	Doc string
	// Embedded lists, for a struct type, the fields it has through embedding.
	Embedded string
	// Methods lists, for a type, the declarations of its methods.
	Methods string
	Range   Range

	// PkgPath and ObjPath identify an object of another package.
	PkgPath string
	ObjPath string
	// Declared reports that Doc answers for that object, its declaring
	// source having been read (see WithDeclarations).
	Declared bool

	// Object is what the identifier resolves to; nil for the name in a
	// package clause.
	Object types.Object
	// Link names the documentation page of what is hovered.
	Link Link
	// PackageClause reports that the hovered name is that of a package clause.
	PackageClause bool
}

// IsPackage reports that the hover describes a package.
func (i *HoverInfo) IsPackage() bool {
	_, name := i.Object.(*types.PkgName)
	return name || i.PackageClause
}

// Declaration is where the source declares an object.
type Declaration struct {
	Fset *token.FileSet
	File *ast.File
	Pos  token.Pos // of the declaring identifier
}

// Trimmed returns d with File cut down to the top-level declaration holding
// Pos, so that keeping d does not keep the rest of the file. It answers every
// question about that declaration as d does; d is returned as it is if Pos is
// in no declaration.
func (d Declaration) Trimmed() Declaration {
	i := declIndex(d.File, d.Pos)
	if i < 0 {
		return d
	}
	decl := d.File.Decls[i]
	// The comments above and beside the declaration hang off its nodes; only
	// those within it are looked up by position.
	first := commentIndex(d.File, decl.Pos())
	last := commentIndex(d.File, decl.End())
	d.File = &ast.File{
		Package:   d.File.Package,
		Name:      d.File.Name,
		Decls:     []ast.Decl{decl},
		Comments:  slices.Clone(d.File.Comments[first:last]),
		FileStart: d.File.FileStart,
		FileEnd:   d.File.FileEnd,
	}
	return d
}

// declIndex returns the index of file's top-level declaration holding pos, -1
// if none does.
func declIndex(file *ast.File, pos token.Pos) int {
	i := sort.Search(len(file.Decls), func(i int) bool { return file.Decls[i].End() > pos })
	if i < len(file.Decls) && file.Decls[i].Pos() <= pos {
		return i
	}
	return -1
}

// commentIndex returns the index of file's first comment starting at pos or
// later.
func commentIndex(file *ast.File, pos token.Pos) int {
	return sort.Search(len(file.Comments), func(i int) bool { return file.Comments[i].Pos() >= pos })
}

// mentionsAround reports whether a comment in, above or trailing the top-level
// declaration holding pos contains text. It may also find one trailing the
// declaration before.
func mentionsAround(file *ast.File, pos token.Pos, text string) bool {
	i := declIndex(file, pos)
	if i < 0 {
		return true
	}
	lo, hi := file.FileStart, file.FileEnd+1
	if i > 0 {
		lo = file.Decls[i-1].End()
	}
	if i+1 < len(file.Decls) {
		hi = file.Decls[i+1].Pos()
	}
	for _, g := range file.Comments[commentIndex(file, lo):commentIndex(file, hi)] {
		if slices.ContainsFunc(g.List, func(c *ast.Comment) bool { return strings.Contains(c.Text, text) }) {
			return true
		}
	}
	return false
}

// HoverOption configures a Hover or SignatureHelp query.
type HoverOption func(*hoverer)

// WithDeclarations supplies the source declaring an object of another
// package, from which its doc comment and its declaration as written come.
func WithDeclarations(find func(obj types.Object) (Declaration, bool)) HoverOption {
	return func(h *hoverer) { h.find = find }
}

// WithArch sizes types as on goarch rather than on the architecture this
// binary was built for. An architecture go/types does not know changes
// nothing.
func WithArch(goarch string) HoverOption {
	return func(h *hoverer) {
		if sizes := types.SizesFor("gc", goarch); sizes != nil {
			h.sizes = sizes
		}
	}
}

// WithinString asks SignatureHelp for help inside a string literal too, which
// a user who asked for it, or already sees it, wants.
func WithinString() HoverOption {
	return func(h *hoverer) { h.inString = true }
}

// hoverer answers one query against a file of a checked package.
type hoverer struct {
	cp       *check.CheckedPackage
	file     *ast.File
	q        types.Qualifier
	sizes    types.Sizes
	find     func(obj types.Object) (Declaration, bool)
	inString bool
}

func newHoverer(cp *check.CheckedPackage, file *ast.File, opts []HoverOption) *hoverer {
	h := &hoverer{
		cp: cp, file: file,
		q:     fileQualifier(cp.Info(), cp.Package(), file),
		sizes: types.SizesFor("gc", build.Default.GOARCH),
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// Hover resolves the identifier or import path at offset (a byte offset from
// the start of file) to what a hover says about it. It returns (nil, nil) if
// offset does not land on either.
func Hover(cp *check.CheckedPackage, file string, offset int, opts ...HoverOption) (*HoverInfo, error) {
	astFile, pos, tf, err := locate(cp, file, offset)
	if err != nil {
		return nil, err
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	h := newHoverer(cp, astFile, opts)

	info, node := h.resolve(path)
	if info == nil {
		return nil, nil
	}
	info.Range = rangeOf(tf, node.Pos(), node.End())
	return info, nil
}

// HoverPredeclared describes obj, which is predeclared, declared by package
// unsafe or the Error method of error, as Hover does where file uses it. The
// result has no Range.
func HoverPredeclared(cp *check.CheckedPackage, file *ast.File, obj types.Object, opts ...HoverOption) *HoverInfo {
	return newHoverer(cp, file, opts).object(nil, nil, obj)
}

// resolve describes what path, the nodes around a position, is on, and
// returns the node that names it.
func (h *hoverer) resolve(path []ast.Node) (*HoverInfo, ast.Node) {
	if spec := enclosingImport(path); spec != nil {
		if spec.Name != nil && path[0] == spec.Name {
			return h.importSpec(spec), spec.Name
		}
		return h.importSpec(spec), spec.Path
	}
	id := identAt(path)
	if id == nil {
		return nil, nil
	}
	if id == h.file.Name {
		return h.packageClause(), id
	}
	if obj := h.cp.Info().ObjectOf(id); obj != nil {
		return h.object(id, path, h.cp.Declared(obj)), id
	}
	if assert := typeSwitchVar(id, path); assert != nil {
		return h.typeSwitchSymbol(id, path, assert), id
	}
	return nil, nil
}

// identAt returns the innermost *ast.Ident in path, or nil if path's
// innermost node is not an identifier.
func identAt(path []ast.Node) *ast.Ident {
	if len(path) == 0 {
		return nil
	}
	id, _ := path[0].(*ast.Ident)
	return id
}

// enclosingImport returns the import spec path is inside, if any.
func enclosingImport(path []ast.Node) *ast.ImportSpec {
	for _, n := range path[:min(len(path), 2)] {
		if spec, ok := n.(*ast.ImportSpec); ok {
			return spec
		}
	}
	return nil
}

// importSpec describes the package spec imports. A hover on the import
// itself links nowhere.
func (h *hoverer) importSpec(spec *ast.ImportSpec) *HoverInfo {
	var obj types.Object
	if spec.Name != nil {
		obj = h.cp.Info().Defs[spec.Name]
	} else {
		obj = h.cp.Info().Implicits[spec]
	}
	if name, ok := obj.(*types.PkgName); ok {
		return &HoverInfo{Signature: "package " + name.Imported().Name(), Object: name}
	}
	// A dot or blank import declares no name to look the package up by.
	p, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return nil
	}
	for _, dep := range h.cp.Package().Imports() {
		if dep.Path() == p {
			return &HoverInfo{Signature: "package " + dep.Name(), Object: types.NewPkgName(spec.Pos(), h.cp.Package(), dep.Name(), dep)}
		}
	}
	return nil
}

func (h *hoverer) packageClause() *HoverInfo {
	info := &HoverInfo{Signature: "package " + h.cp.Package().Name(), PackageClause: true}
	for _, f := range h.cp.Files() {
		if f.Doc != nil {
			info.Doc = f.Doc.Text()
			break
		}
	}
	return info
}

// typeSwitchVar returns the variable a type switch guard declares at id,
// which the type checker records in no object of its own.
func typeSwitchVar(id *ast.Ident, path []ast.Node) *ast.TypeAssertExpr {
	if len(path) < 3 {
		return nil
	}
	assign, ok := path[1].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || assign.Lhs[0] != id || len(assign.Rhs) != 1 {
		return nil
	}
	if _, ok := path[2].(*ast.TypeSwitchStmt); !ok {
		return nil
	}
	assert, _ := assign.Rhs[0].(*ast.TypeAssertExpr)
	return assert
}

func (h *hoverer) typeSwitchSymbol(id *ast.Ident, path []ast.Node, assert *ast.TypeAssertExpr) *HoverInfo {
	typ := h.cp.Info().TypeOf(assert.X)
	if typ == nil {
		return nil
	}
	v := types.NewVar(id.Pos(), h.cp.Package(), id.Name, typ)
	return &HoverInfo{
		Signature: typecheck.ObjectString(v, h.q),
		Doc:       declarationDoc(h.cp.FileSet(), h.file, path, id.Pos()),
		Object:    v,
	}
}

// object describes obj, which the identifier id, at the start of path,
// declares or refers to.
func (h *hoverer) object(id *ast.Ident, path []ast.Node, obj types.Object) *HoverInfo {
	info := &HoverInfo{Object: obj, Link: h.link(id, path, obj)}
	if name, ok := obj.(*types.PkgName); ok {
		info.Signature = "package " + name.Imported().Name()
		return info
	}
	if obj.Pkg() == nil || obj.Pkg() == types.Unsafe {
		info.Signature = typecheck.ObjectString(obj, h.q)
		hoverBuiltin(obj, info)
		return info
	}

	decl, declared := h.declaration(obj)
	// No documentation page has what only a test file declares.
	if declared && strings.HasSuffix(decl.Fset.Position(decl.Pos).Filename, "_test.go") {
		info.Link = Link{}
	}
	info.Signature, info.Brief = h.signature(id, obj, decl, declared)
	if through := h.throughNote(id, path); through != "" {
		info.Signature += " // " + through
		if info.Brief != "" {
			info.Brief += " // " + through
		}
	}
	// A field's tag follows what is said about the field.
	if v, ok := obj.(*types.Var); ok && v.IsField() && declared {
		if tag := fieldTag(decl); tag != "" {
			info.Signature += " " + tag
		}
	}
	if t, ok := obj.(*types.TypeName); ok {
		info.Methods = h.methods(t)
		info.Embedded = h.embedded(t)
	}
	info.Note = h.layoutNote(id, path, obj)
	if declared {
		p, _ := astutil.PathEnclosingInterval(decl.File, decl.Pos, decl.Pos)
		info.Doc = declarationDoc(decl.Fset, decl.File, p, decl.Pos)
	}
	h.locate(info, obj, declared)
	return info
}

// locate records where obj, declared outside the checked package, is found.
func (h *hoverer) locate(info *HoverInfo, obj types.Object, declared bool) {
	if obj.Pkg() == h.cp.Package() {
		return
	}
	// OriginObject normalizes a field or method reached through an
	// instantiated generic type to its declaration, which alone has an
	// objectpath.
	if objPath, err := typecheck.ObjectPath(depcheck.OriginObject(obj)); err == nil {
		info.PkgPath, info.ObjPath = obj.Pkg().Path(), string(objPath)
		info.Declared = declared
	}
}

// declaration returns the source declaring obj.
func (h *hoverer) declaration(obj types.Object) (Declaration, bool) {
	switch obj.Pkg() {
	case nil, types.Unsafe:
		return Declaration{}, false
	case h.cp.Package():
		pos := obj.Pos()
		i := slices.IndexFunc(h.cp.Files(), func(f *ast.File) bool { return pos >= f.FileStart && pos <= f.FileEnd })
		if i < 0 {
			return Declaration{}, false
		}
		return Declaration{Fset: h.cp.FileSet(), File: h.cp.Files()[i], Pos: pos}, true
	}
	if h.find == nil {
		return Declaration{}, false
	}
	return h.find(depcheck.OriginObject(obj))
}
