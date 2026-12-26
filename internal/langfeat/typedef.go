package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/typecheck"
	"golang.org/x/tools/go/ast/astutil"
)

// TypeDefInfo is the result of a TypeDefinition query: where the named type
// of the queried identifier is declared.
//
// When the type is declared in cp's own package, SameFile and Range locate
// it directly (the same byte-offset coordinate system every other position
// in this package uses). When it is declared in a different package,
// SameFile is "" and PkgPath/ObjPath identify it instead, for the server
// layer to resolve through the on-disk facts index (internal/xref): unlike
// Hover's docForObject, a different package's source position is not
// available from cp's own AST/types.Info. When the type is predeclared
// (e.g. error, or a basic type like int -- gopls's own TypeDefinition
// resolves both the same way, see typeToObjects's *types.Basic case in
// gopls@v0.23.0's internal/golang/identifier.go), Builtin identifies its
// declaration in the toolchain's $GOROOT/src/builtin/builtin.go instead,
// mirroring BuiltinDefInfo's identical role for plain "Go to Definition".
type TypeDefInfo struct {
	SameFile string
	Range    Range

	PkgPath string
	ObjPath string

	Builtin *BuiltinDefInfo
}

// TypeDefinition returns the first of TypeDefinitions, nil if there is none.
func TypeDefinition(cp *check.CheckedPackage, file string, offset int) (*TypeDefInfo, error) {
	infos, err := TypeDefinitions(cp, file, offset)
	if err != nil || len(infos) == 0 {
		return nil, err
	}
	return &infos[0], nil
}

// TypeDefinitions returns where the types of the innermost typed expression
// at offset (a byte offset from the start of file) are declared, as gopls
// finds them: the named or predeclared type itself, or the one a pointer,
// slice, array or channel of it holds, and one for each result of a function
// or value of a call. It returns none for any other type.
func TypeDefinitions(cp *check.CheckedPackage, file string, offset int) ([]TypeDefInfo, error) {
	astFile, pos, _, err := locate(cp, file, offset)
	if err != nil {
		return nil, err
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	t := enclosingType(cp.Info(), path)
	if t == nil {
		return nil, nil
	}
	var out []TypeDefInfo
	for _, tn := range typeNames(t) {
		info, err := typeDefOf(cp, tn)
		if err != nil {
			return nil, err
		}
		if info != nil {
			out = append(out, *info)
		}
	}
	return out, nil
}

// enclosingType returns the type of the innermost expression of path that has
// one. The variable a type switch declares has that of what is switched on.
func enclosingType(info *types.Info, path []ast.Node) types.Type {
	for i, n := range path {
		expr, ok := n.(ast.Expr)
		if !ok {
			continue
		}
		if switched := switchedExpr(path[i:]); switched != nil {
			expr = switched
		}
		if id, ok := expr.(*ast.Ident); ok {
			if obj := info.ObjectOf(id); obj != nil {
				return obj.Type()
			}
			continue
		}
		if t := info.TypeOf(expr); t != nil {
			return t
		}
	}
	return nil
}

// switchedExpr returns x if path leads from the v of "switch v := x.(type)",
// else nil.
func switchedExpr(path []ast.Node) ast.Expr {
	if len(path) < 3 {
		return nil
	}
	assign, ok := path[1].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 || assign.Lhs[0] != path[0] {
		return nil
	}
	if _, ok := path[2].(*ast.TypeSwitchStmt); !ok {
		return nil
	}
	assert, ok := ast.Unparen(assign.Rhs[0]).(*ast.TypeAssertExpr)
	if !ok {
		return nil
	}
	return assert.X
}

// typeDefOf returns where tn is declared, nil if that cannot be told.
func typeDefOf(cp *check.CheckedPackage, tn *types.TypeName) (*TypeDefInfo, error) {
	if tn.Pkg() == nil {
		// A predeclared type (error, int, string, ...): resolved into
		// builtin.go, the same pseudo-package gopls's own TypeDefinition
		// resolves these against (see builtinDecl in
		// gopls@v0.23.0's internal/golang/definition.go).
		info, ok := builtinDefInfoFor(tn)
		if !ok {
			return nil, nil
		}
		return &TypeDefInfo{Builtin: info}, nil
	}
	if tn.Pkg() == cp.Package() {
		return sameFileTypeDef(cp, tn)
	}

	objPath, err := typecheck.ObjectPath(tn)
	if err == nil {
		return &TypeDefInfo{PkgPath: tn.Pkg().Path(), ObjPath: string(objPath)}, nil
	}
	return nil, nil // not reachable via export data (e.g. a function-local type)
}

// sameFileTypeDef resolves tn's own declaring identifier within cp's
// already-parsed files, for a type declared in cp's own package.
func sameFileTypeDef(cp *check.CheckedPackage, tn *types.TypeName) (*TypeDefInfo, error) {
	declFile, tf, ok := fileContaining(cp, tn.Pos())
	if !ok {
		return nil, nil
	}
	declPath, _ := astutil.PathEnclosingInterval(declFile, tn.Pos(), tn.Pos())
	declID := identAt(declPath)
	if declID == nil {
		return nil, nil
	}
	return &TypeDefInfo{SameFile: tf.Name(), Range: rangeOf(tf, declID.Pos(), declID.End())}, nil
}

// typeNames returns the named and predeclared types t stands for: an alias's
// or named type's own, those a pointer, slice, array or channel holds, and
// those of a signature's results or a tuple.
func typeNames(t types.Type) []*types.TypeName {
	switch t := t.(type) {
	case *types.Alias:
		return []*types.TypeName{t.Origin().Obj()}
	case *types.Named:
		return []*types.TypeName{t.Origin().Obj()}
	case *types.Basic:
		if tn, ok := types.Universe.Lookup(t.Name()).(*types.TypeName); ok {
			return []*types.TypeName{tn}
		}
	case *types.Pointer:
		return typeNames(t.Elem())
	case *types.Slice:
		return typeNames(t.Elem())
	case *types.Array:
		return typeNames(t.Elem())
	case *types.Chan:
		return typeNames(t.Elem())
	case *types.Signature:
		return typeNames(t.Results())
	case *types.Tuple:
		var out []*types.TypeName
		for v := range t.Variables() {
			out = append(out, typeNames(v.Type())...)
		}
		return out
	}
	return nil
}

// fileContaining returns the *ast.File and *token.File in cp's own package
// containing pos.
func fileContaining(cp *check.CheckedPackage, pos token.Pos) (*ast.File, *token.File, bool) {
	tf := cp.FileSet().File(pos)
	if tf == nil {
		return nil, nil, false
	}
	for _, f := range cp.Files() {
		if cp.FileSet().File(f.Pos()) == tf {
			return f, tf, true
		}
	}
	return nil, nil, false
}
