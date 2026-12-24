package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/types/objectpath"
)

// HoverInfo is the result of a Hover query: a symbol's type signature, its
// doc comment (if available), and the source range of the identifier the
// query resolved. Doc is already the answer for an object declared in cp's
// own package; for one declared in a DIFFERENT package, Doc is "" and
// PkgPath/ObjPath identify it instead — the same split
// CompletionDocInfo/TypeDefInfo already use — for the server layer to
// resolve through the workspace facts index (a root package) or
// internal/depcheck (a standard library/module dependency), mirroring
// handlers_nav.go's completionDoc.
type HoverInfo struct {
	Signature string
	Doc       string
	// Methods lists, for a named type, the declarations of its methods.
	Methods string
	// Type reports that the identifier names a defined type, whose
	// declaration reads best as written.
	Type  bool
	Range Range

	PkgPath string
	ObjPath string
}

// Hover resolves the identifier at offset (a byte offset from the start of
// file) to its type signature and doc comment. It returns (nil, nil) if
// offset does not land on a resolvable identifier.
func Hover(cp *check.CheckedPackage, file string, offset int) (*HoverInfo, error) {
	astFile, pos, tf, err := locate(cp, file, offset)
	if err != nil {
		return nil, err
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	id := identAt(path)
	if id == nil {
		return nil, nil
	}
	obj := cp.Info().ObjectOf(id)
	if obj == nil {
		return nil, nil
	}
	q := fileQualifier(cp.Info(), cp.Package(), astFile)
	info := &HoverInfo{
		Signature: hoverSignature(cp, obj, q),
		Methods:   methodList(obj, q),
		Range:     rangeOf(tf, id.Pos(), id.End()),
	}
	if t, ok := obj.(*types.TypeName); ok && t.Pkg() != nil && !t.IsAlias() {
		_, info.Type = t.Type().(*types.Named)
	}
	switch {
	case obj.Pkg() == cp.Package():
		info.Doc = docForObject(cp, obj)
	case obj.Pkg() == nil:
		hoverBuiltin(obj, info)
	default:
		// depcheck.OriginObject normalizes a field/method reached through an
		// instantiated generic type (e.g. connect.Request[T].Msg) to its
		// origin declaration -- see its doc for why objectpath.For cannot
		// encode a path for the synthetic, as-instantiated object directly.
		if objPath, err := objectpath.For(depcheck.OriginObject(obj)); err == nil {
			info.PkgPath, info.ObjPath = obj.Pkg().Path(), string(objPath)
		}
	}
	return info, nil
}

// hoverBuiltin fills in info.Signature/Doc for obj, a universe
// (predeclared) object or the error interface's Error method
// (obj.Pkg() == nil) — mirrors gopls's own hoverBuiltin (gopls@v0.23.0's
// internal/golang/hover.go): the Error method keeps info's
// already-computed types.ObjectString signature and gets no doc (gopls's
// own simplification for that one case — see its TODO — mirrored here
// rather than improved on, for parity); every other builtin gets its
// builtin.go declaration (rendered with its doc comment stripped out) as
// Signature, and that doc comment as Doc. info.Signature is left as its
// already-computed types.ObjectString fallback if GOROOT/builtin.go cannot
// be resolved or parsed (a missing or corrupt toolchain install).
func hoverBuiltin(obj types.Object, info *HoverInfo) {
	if obj.Name() == "Error" {
		return
	}
	id, file, fset, ok := resolveBuiltinIdent(obj)
	if !ok {
		return
	}
	signature, doc := builtinDeclText(fset, file, id)
	if signature != "" {
		info.Signature = signature
	}
	info.Doc = doc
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

// docForObject returns obj's doc comment, if obj is declared within cp's
// own package (so its declaration is among cp.Files()). Objects from
// imported packages have no doc: only export data, not source, is
// available for them.
func docForObject(cp *check.CheckedPackage, obj types.Object) string {
	if obj.Pkg() != cp.Package() {
		return ""
	}
	pos := obj.Pos()
	tf := cp.FileSet().File(pos)
	if tf == nil {
		return ""
	}
	var declFile *ast.File
	for _, f := range cp.Files() {
		if cp.FileSet().File(f.Pos()) == tf {
			declFile = f
			break
		}
	}
	if declFile == nil {
		return ""
	}
	path, _ := astutil.PathEnclosingInterval(declFile, pos, pos)
	return declDoc(path, pos)
}

// declDoc returns the doc comment of the declaration, along path, of the
// name at pos. A name declared without one, a local variable say, has none,
// whatever the declarations around it say about themselves.
func declDoc(path []ast.Node, pos token.Pos) string {
	for i, n := range path {
		switch d := n.(type) {
		case *ast.FuncDecl:
			if d.Name.Pos() == pos {
				return d.Doc.Text()
			}
			return ""
		case *ast.TypeSpec:
			if d.Name.Pos() == pos {
				return specDoc(d.Doc, path[i+1:])
			}
		case *ast.ValueSpec:
			if slices.ContainsFunc(d.Names, func(id *ast.Ident) bool { return id.Pos() == pos }) {
				return specDoc(d.Doc, path[i+1:])
			}
		case *ast.Field:
			if slices.ContainsFunc(d.Names, func(id *ast.Ident) bool { return id.Pos() == pos }) || len(d.Names) == 0 {
				if d.Doc != nil {
					return d.Doc.Text()
				}
				return d.Comment.Text()
			}
		}
	}
	return ""
}

// specDoc returns a spec's own doc, or else that of the declaration around
// it, the first of outer.
func specDoc(own *ast.CommentGroup, outer []ast.Node) string {
	if own != nil {
		return own.Text()
	}
	if len(outer) > 0 {
		if decl, ok := outer[0].(*ast.GenDecl); ok {
			return decl.Doc.Text()
		}
	}
	return ""
}
