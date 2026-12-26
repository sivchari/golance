package rename

import (
	"go/ast"
	"go/token"
	"regexp"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// docMentions returns where the doc comment of the declaration at id names
// id as a whole word, the mentions a rename of id rewrites. Directive lines
// are left out.
func docMentions(fset *token.FileSet, astFile *ast.File, id *ast.Ident) []token.Pos {
	path, _ := astutil.PathEnclosingInterval(astFile, id.Pos(), id.End())
	doc := findDocOwner(fset, astFile, id, path)
	if doc == nil {
		return nil
	}
	tf := fset.File(astFile.Pos())
	nameRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(id.Name) + `\b`)
	var mentions []token.Pos
	for _, c := range doc.List {
		if isDirectiveComment(c.Text) {
			continue
		}
		// go/parser strips \r from Comment.Text, so a later line's start is
		// looked up from tf's own line table (tf.LineStart) rather than
		// derived by summing stripped-line lengths, keeping byte offsets
		// correct even when the source uses CRLF line endings.
		lines := strings.Split(c.Text, "\n")
		// Not Line, which a //line directive moves away from LineStart's lines.
		firstLine := tf.PositionFor(c.Pos(), false).Line
		for i, line := range lines {
			lineStart := c.Pos()
			if i > 0 {
				lineStart = tf.LineStart(firstLine + i)
			}
			for _, m := range nameRe.FindAllStringIndex(line, -1) {
				mentions = append(mentions, lineStart+token.Pos(m[0]))
			}
		}
	}
	return mentions
}

// findDocOwner returns the doc comment gopls's own renamer would rewrite
// for id, whose ancestor chain -- innermost (id itself) first -- is path,
// as returned by [astutil.PathEnclosingInterval]. Mirrors gopls's
// internal/golang.docComment: the first *ast.FuncDecl, *ast.Field, or
// *ast.GenDecl found while walking outward owns the comment; a
// *ast.TypeSpec or *ast.ValueSpec only owns it if it carries its own Doc
// (a per-spec comment inside a grouped declaration), otherwise the walk
// continues past it to its own enclosing GenDecl; any other node kind
// means there is no doc comment, with one exception -- gopls also treats a
// comment immediately above a "name := expr" statement as that
// declaration's doc, since ":=" has no Doc field of its own to carry one
// (see precedingComment).
func findDocOwner(fset *token.FileSet, astFile *ast.File, id *ast.Ident, path []ast.Node) *ast.CommentGroup {
	for _, n := range path {
		switch decl := n.(type) {
		case *ast.FuncDecl:
			return decl.Doc
		case *ast.Field:
			return decl.Doc
		case *ast.GenDecl:
			return decl.Doc
		case *ast.TypeSpec:
			if decl.Doc != nil {
				return decl.Doc
			}
		case *ast.ValueSpec:
			if decl.Doc != nil {
				return decl.Doc
			}
		case *ast.Ident:
			// id itself, the walk's own starting point; keep going outward.
		case *ast.AssignStmt:
			if decl.Tok != token.DEFINE {
				return nil
			}
			return precedingComment(fset, astFile, id)
		default:
			return nil
		}
	}
	return nil
}

// precedingComment returns the comment group ending on the line
// immediately above id's own line, the ":=" doc-comment convention
// findDocOwner's *ast.AssignStmt case implements.
func precedingComment(fset *token.FileSet, astFile *ast.File, id *ast.Ident) *ast.CommentGroup {
	identLine := fset.Position(id.Pos()).Line
	for _, c := range astFile.Comments {
		if c.Pos() > id.Pos() {
			continue
		}
		if fset.Position(c.End()).Line+1 == identLine {
			return c
		}
	}
	return nil
}

// isDirectiveComment reports whether text -- a single "//"-style comment
// line's full text, including its leading "//" -- is a compiler or tool
// directive (e.g. "//go:generate", "//line file:1") rather than doc prose,
// using the same "//line " / "//[a-z0-9]+:[a-z0-9]" shape go/printer and
// gopls itself both recognize a directive by. A rename must skip these:
// rewriting inside one would corrupt the directive instead of renaming a
// mention of oldName, and a directive is never doc prose in the first
// place.
func isDirectiveComment(text string) bool {
	if len(text) < 3 || text[1] != '/' {
		return false
	}
	c := text[2:]
	if c == "" {
		return false
	}
	if strings.HasPrefix(c, "line ") {
		return true
	}
	colon := strings.IndexByte(c, ':')
	if colon <= 0 || colon+1 >= len(c) {
		return false
	}
	for i := 0; i <= colon+1; i++ {
		if i == colon {
			continue
		}
		b := c[i]
		if (b < 'a' || b > 'z') && (b < '0' || b > '9') {
			return false
		}
	}
	return true
}
