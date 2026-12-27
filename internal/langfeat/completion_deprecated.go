package langfeat

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

// DeprecatedNames returns the names f declares whose documentation has a
// "Deprecated:" paragraph, a method named "Type.Method".
func DeprecatedNames(f *ast.File) map[string]bool {
	out := map[string]bool{}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if !isDeprecatedDoc(d.Doc) {
				continue
			}
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) == 1 {
				name = receiverName(d.Recv.List[0].Type) + "." + name
			}
			out[name] = true
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				deprecatedSpec(d, spec, out)
			}
		}
	}
	return out
}

func deprecatedSpec(d *ast.GenDecl, spec ast.Spec, out map[string]bool) {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		if isDeprecatedDoc(d.Doc) || isDeprecatedDoc(s.Doc) {
			out[s.Name.Name] = true
		}
	case *ast.ValueSpec:
		if isDeprecatedDoc(d.Doc) || isDeprecatedDoc(s.Doc) {
			for _, name := range s.Names {
				out[name.Name] = true
			}
		}
	}
}

// receiverName returns the type name of a method receiver expression.
func receiverName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

func deprecatedPositions(files []*ast.File) map[token.Pos]bool {
	out := map[token.Pos]bool{}
	mark := func(doc *ast.CommentGroup, names ...*ast.Ident) {
		if isDeprecatedDoc(doc) {
			for _, name := range names {
				out[name.Pos()] = true
			}
		}
	}
	for _, f := range files {
		if !mentionsDeprecation(f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch d := n.(type) {
			case *ast.FuncDecl:
				mark(d.Doc, d.Name)
				return false
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						mark(d.Doc, s.Name)
						mark(s.Doc, s.Name)
					case *ast.ValueSpec:
						mark(d.Doc, s.Names...)
						mark(s.Doc, s.Names...)
					}
				}
			case *ast.Field:
				mark(d.Doc, d.Names...)
				mark(d.Comment, d.Names...)
			}
			return true
		})
	}
	return out
}

func mentionsDeprecation(f *ast.File) bool {
	return slices.ContainsFunc(f.Comments, isDeprecatedDoc)
}

// isDeprecatedDoc reports whether doc has a paragraph starting
// "Deprecated:", the convention go doc recognizes.
func isDeprecatedDoc(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	text := doc.Text()
	return strings.HasPrefix(text, "Deprecated:") || strings.Contains(text, "\n\nDeprecated:")
}
