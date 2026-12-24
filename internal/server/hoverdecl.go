package server

import (
	"context"
	"go/doc/comment"
	"go/parser"
	"go/token"
	"strings"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/xref"
)

// completeFromDecl completes signature, the hover signature of the object
// named at cf's offset and declared in another package, from the source of
// its declaration (see langfeat.DeclSignature).
func (s *Server) completeFromDecl(ctx context.Context, cf checkedFileResult, signature string) string {
	if !strings.HasPrefix(signature, "type ") && !strings.HasPrefix(signature, "const ") && !strings.HasPrefix(signature, "field ") {
		return signature
	}
	decl, ok := s.declarationLocation(ctx, cf)
	if !ok {
		return signature
	}
	text, err := s.overlay.ReadFile(decl.File)
	if err != nil {
		return signature
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, decl.File, text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return signature
	}
	return langfeat.DeclSignature(signature, fset, file, int(decl.Line), int(decl.Col))
}

// declarationLocation returns where the object named at cf's offset is
// declared, in the workspace or in a dependency.
func (s *Server) declarationLocation(ctx context.Context, cf checkedFileResult) (xref.Location, bool) {
	if resolver, ok := s.resolverOrWarn(); ok {
		if resolver == nil {
			return xref.Location{}, false // nothing to look declarations up in
		}
		line, col := lineColForByteOffset(cf.text, cf.offset)
		if decls, err := resolver.Definition(ctx, cf.path, int(line), int(col)); err == nil && len(decls) == 1 {
			return decls[0], true
		}
	}
	return s.dependencyDefinition(ctx, cf)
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
