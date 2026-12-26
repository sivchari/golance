package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/sivchari/golance/internal/check"
	"golang.org/x/tools/go/ast/astutil"
)

// declarationDoc returns the doc comment gopls shows for the name declared at
// pos, path leading from it to its file: the declaration's own, else that of
// the group around it, else the comment trailing it; for a variable declared
// alone by assignment, the comment on the lines above.
func declarationDoc(fset *token.FileSet, file *ast.File, path []ast.Node, pos token.Pos) string {
	at := func(id *ast.Ident) bool { return id.Pos() == pos }
	for i, n := range path {
		switch d := n.(type) {
		case *ast.FuncDecl:
			if at(d.Name) {
				return d.Doc.Text()
			}
			return ""
		case *ast.TypeSpec:
			if at(d.Name) {
				return firstComment(d.Doc, groupDoc(path[i+1:]), d.Comment)
			}
		case *ast.ValueSpec:
			if slices.ContainsFunc(d.Names, at) {
				return firstComment(d.Doc, groupDoc(path[i+1:]), d.Comment)
			}
		case *ast.Field:
			// A parameter or a result has a Field too, but no doc.
			if i+2 < len(path) {
				switch path[i+2].(type) {
				case *ast.StructType, *ast.InterfaceType:
					return firstComment(d.Doc, d.Comment)
				}
			}
			return ""
		case *ast.AssignStmt:
			if d.Tok == token.DEFINE && len(d.Lhs) == 1 {
				return commentAbove(fset, file, path[i:])
			}
			return ""
		case *ast.RangeStmt, *ast.LabeledStmt, *ast.BlockStmt:
			return ""
		}
	}
	return ""
}

func groupDoc(outer []ast.Node) *ast.CommentGroup {
	if len(outer) > 0 {
		if decl, ok := outer[0].(*ast.GenDecl); ok {
			return decl.Doc
		}
	}
	return nil
}

func firstComment(groups ...*ast.CommentGroup) string {
	for _, g := range groups {
		if g != nil {
			return g.Text()
		}
	}
	return ""
}

// commentAbove returns the comment ending on the line before the statement
// path starts at, unless it trails the statement before that one.
func commentAbove(fset *token.FileSet, file *ast.File, path []ast.Node) string {
	pos := path[0].Pos()
	line := fset.Position(pos).Line
	for _, g := range file.Comments {
		if g.Pos() > pos {
			break
		}
		if fset.Position(g.End()).Line != line-1 {
			continue
		}
		if prev := previousStmt(path); prev != nil && fset.Position(prev.End()).Line == fset.Position(g.Pos()).Line {
			return ""
		}
		return g.Text()
	}
	return ""
}

// previousStmt returns the statement before the one holding path[0] in the
// nearest list of statements, nil if it is the first.
func previousStmt(path []ast.Node) ast.Stmt {
	for i, n := range path[1:] {
		var list []ast.Stmt
		switch parent := n.(type) {
		case *ast.BlockStmt:
			list = parent.List
		case *ast.CaseClause:
			list = parent.Body
		case *ast.CommClause:
			list = parent.Body
		default:
			continue
		}
		child := path[i]
		at := slices.IndexFunc(list, func(s ast.Stmt) bool { return s == child })
		if at > 0 {
			return list[at-1]
		}
		return nil
	}
	return nil
}

// docForObject returns obj's doc comment, if obj is declared within cp's
// own package (so its declaration is among cp.Files()). Objects from
// imported packages have no doc: only export data, not source, is
// available for them.
func docForObject(cp *check.CheckedPackage, obj types.Object) string {
	declFile := declaringFile(cp, obj)
	if declFile == nil {
		return ""
	}
	pos := obj.Pos()
	// Searching the declaration alone costs what it holds, not the file.
	decl := Declaration{Fset: cp.FileSet(), File: declFile, Pos: pos}.Trimmed()
	path, _ := astutil.PathEnclosingInterval(decl.File, pos, pos)
	return declarationDoc(decl.Fset, decl.File, path, pos)
}

// declaringFile returns the file of cp that declares obj, nil if none does.
func declaringFile(cp *check.CheckedPackage, obj types.Object) *ast.File {
	if obj.Pkg() != cp.Package() {
		return nil
	}
	tf := cp.FileSet().File(obj.Pos())
	if tf == nil {
		return nil
	}
	for _, f := range cp.Files() {
		if cp.FileSet().File(f.Pos()) == tf {
			return f
		}
	}
	return nil
}
