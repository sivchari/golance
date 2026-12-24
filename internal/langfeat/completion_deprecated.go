package langfeat

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

// DeprecatedPositions returns the positions of the names declared in files
// whose documentation has a "Deprecated:" paragraph.
func DeprecatedPositions(files []*ast.File) map[token.Pos]bool {
	return deprecatedPositions(files)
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
