package analysis

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"

	goanalysis "golang.org/x/tools/go/analysis"
)

// embedAnalyzer reports the go:embed mistakes only the compiler would
// otherwise find. Its name is the one the "analyses" setting uses in gopls.
var embedAnalyzer = &goanalysis.Analyzer{
	Name:             nameEmbed,
	Doc:              "check go:embed directives",
	URL:              goplsAnalysisDocs + "embeddirective",
	Run:              runEmbed,
	RunDespiteErrors: true,
}

func embedDirectives(f *ast.File) []*ast.Comment {
	var out []*ast.Comment
	for _, group := range f.Comments {
		for _, c := range group.List {
			if rest, ok := strings.CutPrefix(c.Text, "//go:embed"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
				out = append(out, c)
			}
		}
	}
	return out
}

func importsEmbed(f *ast.File) bool {
	return slices.ContainsFunc(f.Imports, func(s *ast.ImportSpec) bool { return s.Path.Value == `"embed"` })
}

// embedTarget is the variable declaration a directive precedes.
type embedTarget struct {
	spec *ast.ValueSpec
	// grouped is set when the directive precedes a parenthesized block of
	// several specs.
	grouped bool
}

// targetOf returns the declaration following pos, if it is a variable's.
func targetOf(f *ast.File, pos token.Pos) (embedTarget, bool) {
	var (
		target embedTarget
		found  bool
		done   bool
	)
	ast.Inspect(f, func(n ast.Node) bool {
		if done || n == nil || n.End() <= pos {
			return false
		}
		if n.Pos() < pos {
			return true
		}
		switch n := n.(type) {
		case *ast.Comment, *ast.CommentGroup:
			return false
		case *ast.DeclStmt:
			return true
		case *ast.GenDecl:
			if n.Tok == token.VAR && len(n.Specs) > 0 {
				target.spec, _ = n.Specs[0].(*ast.ValueSpec)
				target.grouped, found = len(n.Specs) > 1, true
			}
		case *ast.ValueSpec:
			target.spec, found = n, true
		}
		done = true
		return false
	})
	return target, found && target.spec != nil
}

func inFunction(f *ast.File, pos token.Pos) bool {
	return slices.ContainsFunc(f.Decls, func(d ast.Decl) bool {
		fn, ok := d.(*ast.FuncDecl)
		return ok && fn.Body != nil && fn.Body.Pos() < pos && pos < fn.Body.End()
	})
}

func runEmbed(pass *goanalysis.Pass) (any, error) {
	for _, f := range pass.Files {
		directives := embedDirectives(f)
		for _, c := range directives {
			if !importsEmbed(f) {
				report(pass, c.Pos(), c.End(), `must import "embed" when using go:embed directives`,
					`Add import _ "embed"`,
					goanalysis.TextEdit{Pos: f.Name.End(), End: f.Name.End(), NewText: []byte("\n\nimport _ \"embed\"")})
			}
			target, ok := targetOf(f, c.End())
			if !ok {
				continue
			}
			var problem string
			switch {
			case inFunction(f, c.Pos()):
				problem = "go:embed directive cannot apply to local var"
			case target.grouped || len(target.spec.Names) > 1:
				problem = "go:embed directive must apply to a single var"
			case len(target.spec.Values) > 0:
				problem = "go:embed directive cannot apply to var with initializer"
			default:
				continue
			}
			pass.Report(goanalysis.Diagnostic{Pos: c.Pos(), End: c.End(), Message: problem})
		}
	}
	return nil, nil
}
