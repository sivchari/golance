package langfeat

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/sivchari/golance/internal/typecheck"
	"golang.org/x/tools/go/ast/astutil"
)

// Link names a symbol's documentation page. The zero Link is no page: only an
// exported symbol of package level, or an exported member of an exported
// type, has one.
type Link struct {
	Text     string // "pkg.Name" or "(pkg.Type).Member"
	PkgPath  string
	Fragment string // "Name" or "Type.Member"; "" for the package itself
}

func (h *hoverer) link(id *ast.Ident, path []ast.Node, obj types.Object) Link {
	if name, ok := obj.(*types.PkgName); ok {
		return Link{Text: id.Name, PkgPath: name.Imported().Path()}
	}
	// What a test file sees of its own package is the test build of it, which
	// has no page.
	if obj.Pkg() == h.cp.Package() && strings.HasSuffix(h.cp.FileSet().Position(h.file.FileStart).Filename, "_test.go") {
		return Link{}
	}
	switch o := obj.(type) {
	case *types.Var:
		if o.IsField() {
			return memberLink(o.Origin(), h.fieldWriter(o.Origin()), h.receiver(id, path))
		}
	case *types.Func:
		if recv := o.Signature().Recv(); recv != nil {
			return memberLink(o.Origin(), namedOf(recv.Type()), h.receiver(id, path))
		}
	}
	switch {
	case obj.Pkg() == nil:
		if obj.Parent() != types.Universe {
			return Link{}
		}
		return Link{Text: obj.Name(), PkgPath: "builtin", Fragment: obj.Name()}
	case obj.Pkg() == types.Unsafe:
		return Link{Text: obj.Name(), PkgPath: "unsafe", Fragment: obj.Name()}
	case obj.Exported() && obj.Parent() == obj.Pkg().Scope():
		return Link{Text: obj.Pkg().Name() + "." + obj.Name(), PkgPath: obj.Pkg().Path(), Fragment: obj.Name()}
	}
	return Link{}
}

// memberLink is the link of member, a field or method that owner declares,
// reached through receiver: under its owner's page, or under the receiver's
// when the owner has none.
func memberLink(member types.Object, owner, receiver *types.TypeName) Link {
	// error.Error has no package to document it in.
	if !member.Exported() || member.Pkg() == nil {
		return Link{}
	}
	for _, t := range []*types.TypeName{owner, receiver} {
		if t != nil && t.Exported() && t.Pkg() != nil && t.Parent() == t.Pkg().Scope() {
			return Link{
				Text:     "(" + t.Pkg().Name() + "." + t.Name() + ")." + member.Name(),
				PkgPath:  t.Pkg().Path(),
				Fragment: t.Name() + "." + member.Name(),
			}
		}
	}
	return Link{}
}

// receiver returns the named type the selection of id is made on.
func (h *hoverer) receiver(id *ast.Ident, path []ast.Node) *types.TypeName {
	if len(path) < 2 {
		return nil
	}
	expr, ok := path[1].(*ast.SelectorExpr)
	if !ok || expr.Sel != id {
		return nil
	}
	sel := h.cp.Info().Selections[expr]
	if sel == nil {
		return nil
	}
	return namedOf(sel.Recv())
}

// namedOf returns the name of the named type t is or points to.
func namedOf(t types.Type) *types.TypeName {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if named, ok := types.Unalias(t).(*types.Named); ok {
		return named.Obj()
	}
	return nil
}

// fieldWriter returns the package-level type whose declaration writes out the
// struct declaring field, nil if there is none.
//
// The source says so where it can be read; fieldOwner's answer from the types
// alone can be a type merely defined from the writer, whose struct the export
// data of another package wrote out again.
func (h *hoverer) fieldWriter(field *types.Var) *types.TypeName {
	decl, ok := h.declaration(field)
	if !ok || field.Pkg() == nil {
		return fieldOwner(field)
	}
	path, _ := astutil.PathEnclosingInterval(decl.File, decl.Pos, decl.Pos)
	for i, n := range path {
		if _, ok := n.(*ast.StructType); !ok {
			continue
		}
		// A package-level TypeSpec is under a GenDecl under the File.
		if i+3 >= len(path) {
			return nil
		}
		spec, ok := path[i+1].(*ast.TypeSpec)
		if _, top := path[i+3].(*ast.File); !ok || !top {
			return nil
		}
		var t *types.TypeName
		typecheck.ReadScopes(func() { t, _ = field.Pkg().Scope().Lookup(spec.Name.Name).(*types.TypeName) })
		return t
	}
	return nil
}

// fieldOwner returns the package-level type whose struct declares field. A
// field of a struct nested in another has no owner.
func fieldOwner(field *types.Var) *types.TypeName {
	pkg := field.Pkg()
	if pkg == nil {
		return nil
	}
	var owner *types.TypeName
	typecheck.ReadScopes(func() { owner = declaringType(pkg, field) })
	return owner
}

// declaringType is fieldOwner within pkg, which a decode may be writing into
// unless the caller keeps them out.
//
// Types defined from another share its fields. The one writing the struct out
// is the last to start before the field: positions of different files do not
// overlap, so no other file's type comes between the two.
func declaringType(pkg *types.Package, field *types.Var) *types.TypeName {
	var before, other *types.TypeName
	for _, name := range pkg.Scope().Names() {
		t, ok := pkg.Scope().Lookup(name).(*types.TypeName)
		if !ok || !declaresField(t, field) {
			continue
		}
		if t.Pos() > field.Pos() {
			if other == nil || other.IsAlias() {
				other = t
			}
		} else if before == nil || t.Pos() > before.Pos() {
			before = t
		}
	}
	if before != nil {
		return before
	}
	return other
}

// declaresField reports whether t is a struct type having field.
func declaresField(t *types.TypeName, field *types.Var) bool {
	st, ok := t.Type().Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for f := range st.Fields() {
		if f.Origin() == field {
			return true
		}
	}
	return false
}
