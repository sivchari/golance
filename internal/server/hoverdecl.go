package server

import (
	"context"
	"go/ast"
	"go/doc/comment"
	"go/parser"
	"go/token"
	"strings"

	"github.com/sivchari/golance/internal/langfeat"
)

// typeDeclSource returns the source of the declaration of the type named at
// cf's offset, declared in another package, as hover shows it: with the
// comments on its fields, which types alone do not carry.
func (s *Server) typeDeclSource(ctx context.Context, cf checkedFileResult) (string, bool) {
	resolver, ok := s.resolverOrWarn()
	if !ok {
		return "", false
	}
	line, col := lineColForByteOffset(cf.text, cf.offset)
	decls, err := resolver.Definition(ctx, cf.path, int(line), int(col))
	if err != nil || len(decls) != 1 {
		return "", false
	}
	text, err := s.overlay.ReadFile(decls[0].File)
	if err != nil {
		return "", false
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, decls[0].File, text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return "", false
	}
	var src string
	ast.Inspect(file, func(n ast.Node) bool {
		if spec, ok := n.(*ast.TypeSpec); ok {
			pos := fset.Position(spec.Name.Pos())
			if pos.Line == int(decls[0].Line) && pos.Column == int(decls[0].Col) {
				src = langfeat.TypeSpecSource(fset, file, spec)
			}
		}
		return src == ""
	})
	return src, src != ""
}

func hoverMarkdown(info *langfeat.HoverInfo) string {
	parts := []string{"```go\n" + info.Signature + "\n```"}
	if info.Doc != "" {
		parts = append(parts, strings.TrimSuffix(docMarkdown(info.Doc), "\n"))
	}
	if info.Methods != "" {
		parts = append(parts, "```go\n"+info.Methods+"\n```")
	}
	return strings.Join(parts, "\n\n")
}

// docMarkdown renders a doc comment's text as markdown.
func docMarkdown(text string) string {
	var p comment.Parser
	var pr comment.Printer
	return string(pr.Markdown(p.Parse(text)))
}
