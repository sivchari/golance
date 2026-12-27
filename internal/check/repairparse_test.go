package check

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// TestParseAt_UnfinishedSelector asserts that a file with a selector being
// typed is read with what follows it, at the positions it has, and with the
// errors of the content as it is.
func TestParseAt_UnfinishedSelector(t *testing.T) {
	const head = "package p\n\n// F does.\nfunc F(sq Square) int {\n\ttotal := 0 // none yet\n"
	const after = "\n// After is last.\nfunc After() int { return 2 }\n"
	tests := []struct{ name, src string }{
		{"before return", head + "\tsq.\n\treturn total\n}\n" + after},
		{"before if", head + "\tsq.\n\tif total > 0 {\n\t}\n\treturn total\n}\n" + after},
		{"before for", head + "\tsq.\n\tfor range total {\n\t}\n\treturn total\n}\n" + after},
		{"before a brace", head + "\tsq.\n}\n" + after},
		{"before a const declaration", head + "\tsq.\n\tconst limit = 3\n\treturn limit\n}\n" + after},
		{"at the end of the file", head + "\tsq."},
		{"keyword on the line", head + "\tsq. return total // then\n}\n" + after},
		{"two of them", head + "\tsq.\n\treturn total.\n}\n" + after},
		{"before the next declaration", "package p\n\nvar v = x.\nfunc After() int { return 2 }\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const base = 1000
			p := parseAt(base, "p.go", []byte(tt.src))

			checkContentErrors(t, p, tt.src)
			if p.tok.Base() != base+1 || p.tok.Size() != len(tt.src) || p.tok.LineCount() != lineCount(tt.src) {
				t.Errorf("file of base %d, size %d, %d lines", p.tok.Base(), p.tok.Size(), p.tok.LineCount())
			}
			checkPlaces(t, p, tt.src)
			declaresAfter := slices.ContainsFunc(p.file.Decls, func(d ast.Decl) bool {
				fn, ok := d.(*ast.FuncDecl)
				return ok && fn.Name.Name == "After"
			})
			if strings.Contains(tt.src, "func After") && !declaresAfter {
				t.Error("After is lost")
			}
		})
	}
}

// checkContentErrors asserts that p's errors are those of src as it is.
func checkContentErrors(t *testing.T, p *parsedFile, src string) {
	t.Helper()
	_, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parseMode)
	got := p.errs.Err()
	if (got == nil) != (err == nil) || (err != nil && got.Error() != err.Error()) {
		t.Errorf("errors = %v, want those of the content: %v", got, err)
	}
}

// checkPlaces asserts that the names and comments p read are where src has
// them, and that each name not typed yet is right after its dot.
func checkPlaces(t *testing.T, p *parsedFile, src string) {
	t.Helper()
	wrong := ""
	ast.Inspect(p.file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || wrong != "" {
			return true
		}
		offset := p.tok.Offset(id.Pos())
		switch {
		case id.Name == "_":
			if offset == 0 || src[offset-1] != '.' {
				wrong = "the missing name is not after a dot"
			}
		case !strings.HasPrefix(src[offset:], id.Name):
			wrong = id.Name + " is not at its position"
		}
		return true
	})
	if wrong != "" {
		t.Error(wrong)
	}
	for _, group := range p.file.Comments {
		for _, c := range group.List {
			if !strings.HasPrefix(src[p.tok.Offset(c.Slash):], c.Text) {
				t.Errorf("comment %q is not at its position", c.Text)
			}
		}
	}
}

// lineCount returns how many lines a token.File of src records.
func lineCount(src string) int {
	lines := strings.Count(src, "\n")
	if !strings.HasSuffix(src, "\n") {
		lines++
	}
	return lines
}
